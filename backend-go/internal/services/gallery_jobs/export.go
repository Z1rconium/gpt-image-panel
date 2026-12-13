package galleryjobs

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

func buildNewExportJob(kind, filenamePrefix string, requestedCount int64, status, stage, message string, leaseExp *string, payload map[string]any, now time.Time) *coordination.GalleryJob {
	jobID := randomHex(16)
	var downloadURL *string
	if kind == KindExportDirect {
		jobID = "direct-" + jobID
		downloadURL = strCopyPtr("/api/download-all?export_job_id=" + url.QueryEscape(jobID))
	}
	nowStr := utils.UTCNow(now)
	var startedAt *string
	if status == "running" {
		startedAt = &nowStr
	}
	return &coordination.GalleryJob{
		JobID:          jobID,
		Kind:           kind,
		Status:         status,
		Stage:          &stage,
		Message:        &message,
		Progress:       0,
		Filename:       strCopyPtr(fmt.Sprintf("%s-%s.zip", filenamePrefix, now.UTC().Format("20060102_150405"))),
		DownloadURL:    downloadURL,
		RequestedCount: max(int64(0), requestedCount),
		CreatedAt:      nowStr,
		StartedAt:      startedAt,
		UpdatedAt:      nowStr,
		LeaseExpiresAt: leaseExp,
		Payload:        payload,
	}
}

func (s *Service) activeExportJobCount(ctx context.Context, now time.Time) int {
	c1, _ := s.coord.CountActiveGalleryJobs(ctx, KindExport, now)
	c2, _ := s.coord.CountActiveGalleryJobs(ctx, KindExportDirect, now)
	return c1 + c2
}

// ReserveExportJob queues an async gallery export job subject to the shared export concurrency cap (5).
func (s *Service) ReserveExportJob(ctx context.Context, filenamePrefix string, requestedCount int, payload map[string]any) (*coordination.GalleryJob, error) {
	now := s.now()
	job := buildNewExportJob(KindExport, filenamePrefix, int64(requestedCount), "queued", "queued", "Queued gallery ZIP export", nil, payload, now)
	reserved, err := s.coord.ReserveGalleryJobCapacity(ctx, job, JobKinds[KindExport].CountedKinds, MaxActiveExportJobs, now)
	if err != nil {
		return nil, err
	}
	if reserved == nil {
		activeCount := s.activeExportJobCount(ctx, now)
		return nil, domainRateLimited(fmt.Sprintf("Too many active export jobs (%d). Please wait for existing exports to complete.", activeCount))
	}
	return reserved, nil
}

// ReserveDirectExportSlot reserves a direct-streaming export slot (export_direct) in gallery_jobs.
func (s *Service) ReserveDirectExportSlot(ctx context.Context, filenamePrefix string, requestedCount int, stage, message string, payload map[string]any) (*coordination.GalleryJob, error) {
	now := s.now()
	exp := utils.UTCNow(now.Add(time.Duration(DirectExportSlotLeaseSeconds) * time.Second))
	job := buildNewExportJob(KindExportDirect, filenamePrefix, int64(requestedCount), "running", stage, message, &exp, payload, now)
	reserved, err := s.coord.ReserveGalleryJobCapacity(ctx, job, JobKinds[KindExportDirect].CountedKinds, MaxActiveExportJobs, now)
	if err != nil {
		return nil, err
	}
	if reserved == nil {
		activeCount := s.activeExportJobCount(ctx, now)
		return nil, domainRateLimited(fmt.Sprintf("Too many active export jobs (%d). Please wait for existing exports to complete.", activeCount))
	}
	return reserved, nil
}

func (s *Service) prepareExportCollectionSummary(payload map[string]any) *galleryarchive.CollectionSummary {
	raw, ok := payload["collection"].(map[string]any)
	if !ok {
		return nil
	}
	id, _ := raw["id"].(string)
	name, _ := raw["name"].(string)
	if id == "" || name == "" {
		return nil
	}
	return &galleryarchive.CollectionSummary{ID: id, Name: name}
}

// BuildSelectionSkippedAndRows resolves explicit IDs into ExportRows and initial SkippedEntry records for missing IDs.
func BuildSelectionSkippedAndRows(requestedIDs []string, entries []galleryschema.GalleryEntry) ([]gallerystore.ExportRow, []galleryarchive.SkippedEntry) {
	byID := make(map[string]galleryschema.GalleryEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	rows := make([]gallerystore.ExportRow, 0, len(entries))
	skipped := make([]galleryarchive.SkippedEntry, 0)
	seenMissing := make(map[string]bool)
	for _, id := range requestedIDs {
		e, ok := byID[id]
		if !ok {
			if !seenMissing[id] {
				seenMissing[id] = true
				idCopy := id
				skipped = append(skipped, galleryarchive.SkippedEntry{
					ID:     &idCopy,
					Reason: "gallery_entry_missing",
				})
			}
			continue
		}
		rows = append(rows, gallerystore.ExportRow{Entry: e})
	}
	return rows, skipped
}

// exportRowSourceForJob resolves a job payload into a single-use streaming row
// source plus pre-computed skipped entries. Full and filtered exports stream
// straight from the store's 500-row batch iterator — each batch is delivered
// after Rows are closed and the read connection has been returned, so the
// archive writer consumes rows without ever accumulating them (P1-7).
// Explicit-ID exports keep the materialized ordered rows (bounded by the
// requested selection) so input order, dedupe, and missing statistics stay
// exactly as before.
func (s *Service) exportRowSourceForJob(ctx context.Context, payload map[string]any) (galleryarchive.ExportRowSource, []galleryarchive.SkippedEntry, bool, error) {
	if rawIDs, hasIDs := payload["ids"]; hasIDs && rawIDs != nil {
		var ids []string
		switch v := rawIDs.(type) {
		case []any:
			for _, x := range v {
				if str, ok := x.(string); ok && str != "" {
					ids = append(ids, str)
				}
			}
		case []string:
			ids = append(ids, v...)
		}
		entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, ids)
		if err != nil {
			return nil, nil, false, err
		}
		rows, skipped := BuildSelectionSkippedAndRows(ids, entries)
		return sliceExportRowSource(rows), skipped, false, nil
	}

	if rawFilters, hasFilters := payload["filters"].(map[string]any); hasFilters {
		filters, err := FiltersFromMap(rawFilters)
		if err != nil {
			return nil, nil, false, err
		}
		return s.iterExportRowSource(ctx, filters), nil, false, nil
	}

	return s.iterExportRowSource(ctx, nil), nil, true, nil
}

// iterExportRowSource wraps the store's batch iterator as an archive row source;
// yields run with the DB connection already released.
func (s *Service) iterExportRowSource(ctx context.Context, filters *gallerystore.Filters) galleryarchive.ExportRowSource {
	return func(yield func(row gallerystore.ExportRow, skipReason string) error) error {
		return s.gallery.IterGalleryExportRows(ctx, filters, func(row gallerystore.ExportRow) error {
			return yield(row, "")
		})
	}
}

// sliceExportRowSource adapts materialized rows (explicit-ID selections) to the
// archive row source.
func sliceExportRowSource(rows []gallerystore.ExportRow) galleryarchive.ExportRowSource {
	return func(yield func(row gallerystore.ExportRow, skipReason string) error) error {
		for _, row := range rows {
			if err := yield(row, ""); err != nil {
				return err
			}
		}
		return nil
	}
}

// exportRowFetcher loads entry payloads for one preflight manifest batch.
func (s *Service) exportRowFetcher() galleryarchive.ExportRowFetcher {
	return func(ctx context.Context, ids []string) ([]gallerystore.ExportRow, error) {
		entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		rows := make([]gallerystore.ExportRow, len(entries))
		for i, e := range entries {
			rows[i] = gallerystore.ExportRow{Entry: e}
		}
		return rows, nil
	}
}

// RunExportJob executes one claimed "export" job writing <DATA_DIR>/exports/<job_id>.zip.
func (s *Service) RunExportJob(ctx context.Context, job *coordination.GalleryJob, leaseOwner string) error {
	cfg := s.cfgStore.Load()
	exportsDir := TrustedJobDir(cfg, KindExport)
	if err := os.MkdirAll(exportsDir, 0o755); err != nil {
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), leaseOwner, "fail_gallery_export_job")
		return nil
	}
	destPath := filepath.Join(exportsDir, job.JobID+".zip")
	filename := fmt.Sprintf("gpt-images-%s.zip", s.now().Format("20060102_150405"))
	if job.Filename != nil && *job.Filename != "" {
		filename = *job.Filename
	}

	throttler := newProgressThrottler(func(updates map[string]any) {
		pCtx := ctx
		if pCtx.Err() != nil {
			return
		}
		s.updateAndPublish(pCtx, job.JobID, updates, leaseOwner, "progress_gallery_export_job")
	})

	s.updateAndPublish(ctx, job.JobID, map[string]any{
		"stage":    "preparing",
		"message":  "Preparing gallery ZIP entries",
		"progress": 0,
	}, leaseOwner, "prepare_gallery_export_job")

	source, skipped, includeEmptyCols, err := s.exportRowSourceForJob(ctx, job.Payload)
	if err != nil {
		if isContextError(err) {
			return err
		}
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), leaseOwner, "fail_gallery_export_job")
		return nil
	}

	collections, err := s.gallery.ExportGalleryCollections(ctx)
	if err != nil {
		if isContextError(err) {
			return err
		}
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), leaseOwner, "fail_gallery_export_job")
		return nil
	}

	// job.RequestedCount was measured at enqueue time; the streaming writer
	// recomputes the final count from what it actually processed.
	requestedCount := max(job.RequestedCount, int64(len(skipped)))
	res, err := galleryarchive.WriteGalleryZipFileIter(
		ctx,
		cfg,
		collections,
		source,
		destPath,
		galleryarchive.ExportOptions{
			RequestedCount:          requestedCount,
			InitialSkipped:          skipped,
			Collection:              s.prepareExportCollectionSummary(job.Payload),
			IncludeEmptyCollections: includeEmptyCols,
			Progress: func(updates map[string]any) {
				req := requestedCount
				proc := progressItemCount(updates)
				pct := 5
				if req > 0 {
					pct = min(95, 5+int(math.RoundToEven(float64(min(proc, req))/float64(req)*90.0)))
				}
				u := mapsClone(updates)
				u["progress"] = pct
				throttler.Emit(u, proc >= req)
			},
		},
	)
	if err != nil {
		_ = os.Remove(destPath)
		if isContextError(err) {
			return err
		}
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), leaseOwner, "fail_gallery_export_job")
		return nil
	}

	dlURL := "/api/gallery/export-jobs/" + url.PathEscape(job.JobID) + "/download"
	s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("success", "ready", "ZIP archive ready", nil, map[string]any{
		"filename":        filename,
		"download_url":    dlURL,
		"path":            destPath,
		"requested_count": res.RequestedCount,
		"processed_count": res.RequestedCount,
		"exported_count":  res.ExportedCount,
		"missing_count":   res.MissingCount,
		"bytes_total":     res.BytesTotal,
		"bytes_written":   res.BytesTotal,
	}), leaseOwner, "finish_gallery_export_job")
	return nil
}

// StreamDirectExportZip writes HTTP headers and streams ZIP content directly to w,
// encoding from a preflight manifest (see PrepareDirectDownload / PrepareBatchDownload),
// updating directJob if present. The manifest temp file is discarded on all paths.
// When deleteSlotOnFinish is true (e.g. anonymous /api/gallery/batch/download), the
// temporary export_direct row is deleted in defer.
func (s *Service) StreamDirectExportZip(
	ctx context.Context,
	w http.ResponseWriter,
	manifest *galleryarchive.DirectExportManifest,
	filenamePrefix string,
	opts galleryarchive.ExportOptions,
	directJob *coordination.GalleryJob,
	deleteSlotOnFinish bool,
) {
	if manifest == nil {
		if directJob != nil && !deleteSlotOnFinish {
			errMsg := "Missing gallery export manifest"
			s.updateAndPublish(context.Background(), directJob.JobID, s.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), "", "fail_direct_export_job")
		}
		return
	}
	if deleteSlotOnFinish && directJob != nil && directJob.JobID != "" {
		defer func() {
			_, _ = s.coord.DeleteGalleryJob(context.Background(), KindExportDirect, directJob.JobID)
		}()
	}
	defer manifest.Discard()

	cfg := s.cfgStore.Load()
	collections, err := s.gallery.ExportGalleryCollections(ctx)
	if err != nil {
		if directJob != nil && !deleteSlotOnFinish {
			errMsg := s.redactError(err)
			s.updateAndPublish(context.Background(), directJob.JobID, s.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), "", "fail_direct_export_job")
		}
		return
	}

	// Header counts come from the preflight measurements; nothing is fabricated
	// and 200 is only sent once the manifest (and therefore the first image
	// bytes) is ready.
	reqCount := opts.RequestedCount
	if reqCount <= 0 {
		reqCount = manifest.MatchedCount + int64(len(opts.InitialSkipped))
	}
	expCount := manifest.ExportableCount
	missCount := manifest.SkippedCount + int64(len(opts.InitialSkipped))

	zipName := fmt.Sprintf("%s-%s.zip", filenamePrefix, s.now().Format("20060102_150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Encoding", "identity")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, zipName))
	w.Header().Set("X-Gallery-Requested-Count", fmt.Sprintf("%d", reqCount))
	w.Header().Set("X-Gallery-Exported-Count", fmt.Sprintf("%d", expCount))
	w.Header().Set("X-Gallery-Missing-Count", fmt.Sprintf("%d", missCount))
	if directJob != nil && directJob.JobID != "" {
		w.Header().Set("X-Gallery-Export-Job-Id", directJob.JobID)
	}
	w.WriteHeader(http.StatusOK)

	streamOpts := opts
	streamOpts.RequestedCount = reqCount
	if directJob != nil && !deleteSlotOnFinish {
		throttler := newProgressThrottler(func(updates map[string]any) {
			u := mapsClone(updates)
			proc := progressItemCount(updates)
			pct := 5
			if reqCount > 0 {
				pct = min(95, 5+int(math.RoundToEven(float64(min(proc, reqCount))/float64(reqCount)*90.0)))
			}
			u["progress"] = pct
			s.updateAndPublish(ctx, directJob.JobID, u, "", "progress_direct_export_job")
		})
		origCB := streamOpts.Progress
		streamOpts.Progress = func(updates map[string]any) {
			if origCB != nil {
				origCB(updates)
			}
			throttler.Emit(updates, false)
		}
	}

	res, err := galleryarchive.StreamGalleryZipFromManifest(ctx, cfg, collections, manifest, s.exportRowFetcher(), w, streamOpts)
	if directJob != nil && !deleteSlotOnFinish {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err != nil {
			errMsg := s.redactError(err)
			s.updateAndPublish(cleanCtx, directJob.JobID, s.TerminalUpdate("error", "error", "Failed to stream ZIP archive", &errMsg, nil), "", "fail_direct_export_job")
			return
		}
		s.updateAndPublish(cleanCtx, directJob.JobID, s.TerminalUpdate("success", "ready", "ZIP archive streamed", nil, map[string]any{
			"filename":        zipName,
			"requested_count": res.RequestedCount,
			"processed_count": res.RequestedCount,
			"exported_count":  res.ExportedCount,
			"missing_count":   res.MissingCount,
			"bytes_total":     res.BytesTotal,
			"bytes_written":   res.BytesTotal,
		}), "", "finish_direct_export_job")
	}
}

func mapsClone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
