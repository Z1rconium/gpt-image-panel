package galleryjobs

import (
	"context"
	"log/slog"
	"math"
	"strconv"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

// ReserveImportJob reserves capacity and inserts a queued "import" job in gallery_jobs.
func (s *Service) ReserveImportJob(ctx context.Context, zipPath string, totalCount int, payload map[string]any) (*coordination.GalleryJob, error) {
	now := s.now()
	nowStr := utils.UTCNow(now)
	stage := "queued"
	msg := "Queued gallery ZIP import"
	job := &coordination.GalleryJob{
		JobID:          randomHex(16),
		Kind:           KindImport,
		Status:         "queued",
		Stage:          &stage,
		Message:        &msg,
		Progress:       0,
		Path:           &zipPath,
		RequestedCount: int64(max(0, totalCount)),
		CreatedAt:      nowStr,
		UpdatedAt:      nowStr,
		Payload:        payload,
	}
	reserved, err := s.coord.ReserveGalleryJobCapacity(ctx, job, JobKinds[KindImport].CountedKinds, MaxActiveImportJobs, now)
	if err != nil {
		return nil, err
	}
	if reserved == nil {
		return nil, domainRateLimited("A gallery import job is already queued or running.")
	}
	return reserved, nil
}

// RunImportJob executes one claimed "import" job: validates archive path/contents, writes entries + collections, and frees reservation/tempfile.
func (s *Service) RunImportJob(ctx context.Context, job *coordination.GalleryJob, leaseOwner string) error {
	cfg := s.cfgStore.Load()
	var trustedPath string
	if job.Path != nil {
		if p, ok := ResolveTrustedJobPath(cfg, *job.Path, KindImport); ok {
			trustedPath = p
		}
	}
	reservationID, _ := job.Payload["reservation_id"].(string)

	defer func() {
		cleanCtx := context.Background()
		if reservationID != "" {
			_, _ = s.coord.ReleaseImportUploadReservation(cleanCtx, reservationID, timeNowUTC())
		}
		if trustedPath != "" {
			UnlinkTrustedJobPath(cfg, trustedPath, KindImport, job.JobID, s.logger)
		}
	}()

	requestedCount := max(int64(0), job.RequestedCount)
	var processedCount, importedCount, skippedCount int64
	throttler := newProgressThrottler(func(updates map[string]any) {
		if ctx.Err() != nil {
			return
		}
		s.updateAndPublish(ctx, job.JobID, updates, leaseOwner, "progress_gallery_import_job")
	})

	if trustedPath == "" {
		errMsg := "Import archive path is invalid"
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Gallery import failed", &errMsg, map[string]any{
			"requested_count": requestedCount,
			"processed_count": 0,
			"exported_count":  0,
			"missing_count":   0,
		}), leaseOwner, "fail_gallery_import_job")
		return nil
	}

	s.updateAndPublish(ctx, job.JobID, map[string]any{
		"stage":    "validating",
		"message":  "Validating gallery ZIP archive",
		"progress": 5,
	}, leaseOwner, "prepare_gallery_import_job")

	// A crashed earlier import may have left staged members behind; only one import job runs
	// at a time, so anything past the TTL is guaranteed to be abandoned.
	if swept := gallerystore.SweepStaleImportStaging(cfg, timeNowUTC()); swept > 0 && s.logger != nil {
		s.logger.Info("Swept stale gallery import staging files", slog.Int("count", swept))
	}

	parsed, err := galleryarchive.ParseImportArchive(trustedPath, cfg, func(u map[string]any) {
		if n, ok := u["processed_count"].(int64); ok {
			processedCount = n
		}
		denom := max(requestedCount, processedCount, 1)
		pct := min(90, 5+int(math.RoundToEven(float64(min(processedCount, denom))/float64(denom)*85.0)))
		out := mapsClone(u)
		out["progress"] = pct
		out["requested_count"] = denom
		stageStr, _ := out["stage"].(string)
		force := (stageStr == "validating" || stageStr == "committing") && (processedCount == 0 || processedCount >= denom)
		throttler.Emit(out, force)
	})
	if err != nil {
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Gallery import failed", &errMsg, map[string]any{
			"requested_count": requestedCount,
			"processed_count": processedCount,
			"exported_count":  importedCount,
			"missing_count":   skippedCount,
		}), leaseOwner, "fail_gallery_import_job")
		return nil
	}
	// Any staged temp file the import does not promote must not survive the job.
	defer gallerystore.CleanupImportRecords(parsed.Records)
	collections := parsed.Collections
	records := parsed.Records
	parsedSkipped := parsed.Skipped

	hasCollectionItems := false
	for _, col := range collections {
		if len(col.ImageIDs) > 0 {
			hasCollectionItems = true
			break
		}
	}
	if len(records) == 0 && (len(collections) == 0 || hasCollectionItems) {
		errMsg := "No importable images found"
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Gallery import failed", &errMsg, map[string]any{
			"requested_count": requestedCount,
			"processed_count": processedCount,
			"exported_count":  0,
			"missing_count":   parsedSkipped,
		}), leaseOwner, "fail_gallery_import_job")
		return nil
	}

	s.updateAndPublish(ctx, job.JobID, map[string]any{
		"stage":    "committing",
		"message":  "Saving imported images to gallery",
		"progress": 92,
	}, leaseOwner, "commit_gallery_import_job")

	idMap := make(map[string]string, len(records))
	imported, err := s.gallery.ImportGalleryEntries(ctx, records, idMap)
	if err != nil {
		if isContextError(err) {
			return err
		}
		errMsg := s.redactError(err)
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Gallery import failed", &errMsg, map[string]any{
			"requested_count": requestedCount,
			"processed_count": processedCount,
			"exported_count":  int64(imported),
			"missing_count":   parsedSkipped,
		}), leaseOwner, "fail_gallery_import_job")
		return nil
	}

	if len(collections) > 0 {
		if err := s.gallery.RestoreGalleryCollections(ctx, collections, idMap); err != nil {
			if isContextError(err) {
				return err
			}
			errMsg := s.redactError(err)
			s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", "Gallery import failed", &errMsg, map[string]any{
				"requested_count": requestedCount,
				"processed_count": processedCount,
				"exported_count":  int64(imported),
				"missing_count":   parsedSkipped,
			}), leaseOwner, "fail_gallery_import_job")
			return nil
		}
	}

	if imported > 0 && s.onKickThumbnail != nil {
		s.onKickThumbnail()
	}

	importedCount = int64(imported)
	skippedCount = parsedSkipped + max(int64(0), int64(len(records))-importedCount)
	finalReq := max(requestedCount, importedCount+skippedCount)
	finalProc := max(processedCount, importedCount+skippedCount)
	msg := "Gallery import complete"
	s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("success", "completed", msg, nil, map[string]any{
		"requested_count": finalReq,
		"processed_count": finalProc,
		"exported_count":  importedCount,
		"missing_count":   skippedCount,
	}), leaseOwner, "finish_gallery_import_job")
	return nil
}

var _ = int64Str

func int64Str(n int64) string {
	return strconv.FormatInt(n, 10)
}
