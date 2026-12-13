package galleryjobs

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

// ReserveSyncJob reserves capacity and inserts a queued "sync" job in gallery_jobs.
func (s *Service) ReserveSyncJob(ctx context.Context, totalCount int64, payload map[string]any) (*coordination.GalleryJob, error) {
	now := s.now()
	nowStr := utils.UTCNow(now)
	stage := "queued"
	msg := "Queued R2 gallery sync"
	job := &coordination.GalleryJob{
		JobID:      randomHex(16),
		Kind:       KindSync,
		Status:     "queued",
		Stage:      &stage,
		Message:    &msg,
		Progress:   0,
		TotalCount: max(int64(0), totalCount),
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
		Payload:    payload,
	}
	reserved, err := s.coord.ReserveGalleryJobCapacity(ctx, job, JobKinds[KindSync].CountedKinds, MaxActiveSyncJobs, now)
	if err != nil {
		return nil, err
	}
	if reserved == nil {
		return nil, domainRateLimited("A gallery R2 sync job is already queued or running.")
	}
	return reserved, nil
}

// RunSyncJob executes one claimed "sync" job against Cloudflare R2 using bounded streaming batches.
func (s *Service) RunSyncJob(ctx context.Context, job *coordination.GalleryJob, leaseOwner string) error {
	cfg := s.cfgStore.Load()
	payload := maps.Clone(job.Payload)
	if payload == nil {
		payload = map[string]any{}
	}
	fullReconcile, _ := payload["full_reconcile"].(bool)
	dryRun, _ := payload["dry_run"].(bool)
	startAfter, _ := payload["start_after_filename"].(string)
	startAfter = strings.TrimSpace(startAfter)

	throttler := newProgressThrottler(func(updates map[string]any) {
		if ctx.Err() != nil {
			return
		}
		s.updateAndPublish(ctx, job.JobID, updates, leaseOwner, "progress_gallery_sync_job")
	})

	rawSettings, err := s.settings.LoadR2BackupSettings(ctx)
	if err != nil {
		if isContextError(err) {
			return err
		}
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "R2 gallery sync failed", &errMsg, map[string]any{
			"payload": payload,
		}), leaseOwner, "fail_gallery_sync_job")
		return nil
	}

	eff, err := r2.ResolveBackupSettings(ctx, cfg, rawSettings, true, true, nil)
	if err != nil {
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "R2 gallery sync failed", &errMsg, map[string]any{
			"payload": payload,
		}), leaseOwner, "fail_gallery_sync_job")
		return nil
	}

	totalCount := job.TotalCount
	if totalCount <= 0 {
		cnt, cerr := s.gallery.CountGalleryR2SyncRows(ctx, eff.KeyPrefix, fullReconcile, startAfter)
		if cerr == nil {
			totalCount = cnt
		}
	}

	concurrency := r2.NormalizeConcurrency(cfg.R2SyncConcurrency)
	if s.logger != nil {
		s.logger.Info("Starting gallery R2 sync",
			slogAttrStr("job_id", job.JobID),
			slogAttrBool("full_reconcile", fullReconcile),
			slogAttrBool("dry_run", dryRun),
			slogAttrInt64("total_count", totalCount),
		)
	}

	entriesCh := make(chan []r2.SyncEntry, 2)
	eg, gCtx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		defer close(entriesCh)
		candCh := make(chan []gallerystore.R2SyncCandidate, 2)
		prodEg, prodCtx := errgroup.WithContext(gCtx)
		prodEg.Go(func() error {
			defer close(candCh)
			return s.gallery.StreamGalleryR2SyncBatches(prodCtx, eff.KeyPrefix, fullReconcile, startAfter, gallerystore.DefaultR2SyncBatchSize, candCh)
		})
		prodEg.Go(func() error {
			for batch := range candCh {
				conv := make([]r2.SyncEntry, len(batch))
				for i, c := range batch {
					conv[i] = r2.SyncEntry{
						ID:       c.ID,
						Filename: c.Filename,
						Bytes:    c.Bytes,
						SHA256:   c.SHA256,
					}
				}
				select {
				case <-prodCtx.Done():
					return prodCtx.Err()
				case entriesCh <- conv:
				}
			}
			return nil
		})
		return prodEg.Wait()
	})

	var syncRes r2.SyncResult
	var syncErr error
	eg.Go(func() error {
		// publishSnapshot in r2.SyncGalleryToR2 runs on concurrent upload
		// workers, so ProgressCB may be invoked concurrently; the resume cursor
		// in payload is shared mutable state and must be guarded.
		var payloadMu sync.Mutex
		opts := r2.SyncOptions{
			TotalCount:    totalCount,
			FullReconcile: fullReconcile,
			DryRun:        dryRun,
			Concurrency:   concurrency,
			ClientFactory: s.r2ClientFactory,
			ImagesDir:     cfg.ImagesDir,
			StateRecorder: func(rCtx context.Context, rows []r2.SyncStateRow) error {
				recs := make([]gallerystore.R2SyncStateRecord, len(rows))
				for i, r := range rows {
					recs[i] = gallerystore.R2SyncStateRecord{
						Filename:         r.Filename,
						SHA256:           r.SHA256,
						Bytes:            r.Bytes,
						Key:              r.Key,
						ETag:             r.ETag,
						LastRemoteSeenAt: r.LastRemoteSeenAt,
					}
				}
				return s.gallery.MarkGalleryR2SyncState(rCtx, recs, s.now())
			},
			ProgressCB: func(updates map[string]any) {
				u := mapsClone(updates)
				lastFn, _ := u["last_filename"].(string)
				delete(u, "last_filename")
				stageStr, _ := u["stage"].(string)
				if fullReconcile && lastFn != "" {
					payloadMu.Lock()
					payload["start_after_filename"] = lastFn
					u["payload"] = maps.Clone(payload)
					payloadMu.Unlock()
				}
				if stageStr == "completed" {
					// Final completed payload is written cleanly once SyncGalleryToR2 returns.
					return
				}
				throttler.Emit(u, stageStr == "checkpoint" || stageStr == "preparing" || stageStr == "listing_remote")
			},
		}
		syncRes, syncErr = r2.SyncGalleryToR2(gCtx, cfg, rawSettings, entriesCh, opts)
		return nil
	})

	if err := eg.Wait(); err != nil {
		if isContextError(err) {
			return err
		}
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "R2 gallery sync failed", &errMsg, map[string]any{
			"payload": payload,
		}), leaseOwner, "fail_gallery_sync_job")
		return nil
	}

	if syncErr != nil {
		if isContextError(syncErr) {
			return syncErr
		}
		var r2SyncErr *r2.SyncError
		if errors.As(syncErr, &r2SyncErr) {
			syncRes = r2SyncErr.Result
		}
		errMsg := s.redactError(syncErr)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "R2 gallery sync failed", &errMsg, map[string]any{
			"total_count":            syncRes.TotalCount,
			"compared_count":         syncRes.ComparedCount,
			"uploaded_count":         syncRes.UploadedCount,
			"pending_upload_count":   syncRes.PendingUploadCount,
			"skipped_existing_count": syncRes.SkippedExistingCount,
			"missing_local_count":    syncRes.MissingLocalCount,
			"failed_count":           syncRes.FailedCount,
			"bytes_total":            syncRes.BytesTotal,
			"bytes_uploaded":         syncRes.BytesUploaded,
			"payload":                payload,
		}), leaseOwner, "fail_gallery_sync_job")
		return nil
	}

	delete(payload, "start_after_filename")
	completedMsg := "R2 gallery sync complete"
	if dryRun {
		completedMsg = "R2 gallery sync dry run complete"
	}
	s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("success", "completed", completedMsg, nil, map[string]any{
		"total_count":            syncRes.TotalCount,
		"compared_count":         syncRes.ComparedCount,
		"uploaded_count":         syncRes.UploadedCount,
		"pending_upload_count":   syncRes.PendingUploadCount,
		"skipped_existing_count": syncRes.SkippedExistingCount,
		"missing_local_count":    syncRes.MissingLocalCount,
		"failed_count":           syncRes.FailedCount,
		"bytes_total":            syncRes.BytesTotal,
		"bytes_uploaded":         syncRes.BytesUploaded,
		"payload":                payload,
	}), leaseOwner, "finish_gallery_sync_job")
	return nil
}
