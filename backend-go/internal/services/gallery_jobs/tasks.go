package galleryjobs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

// StartDirectExport validates gallery non-emptiness and reserves a direct ZIP export slot.
func (s *Service) StartDirectExport(ctx context.Context) (*coordination.GalleryJob, error) {
	count, err := s.gallery.GetGalleryCount(ctx, nil)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		hasAssets, aErr := s.gallery.HasAssetCollections(ctx)
		if aErr != nil {
			return nil, aErr
		}
		if !hasAssets {
			return nil, domainerr.New(http.StatusNotFound, "No images in gallery")
		}
	}
	return s.ReserveDirectExportSlot(ctx, "gpt-images", count, "queued", "Waiting for direct gallery ZIP download", map[string]any{
		"ids":             nil,
		"filename_prefix": "gpt-images",
	})
}

// StartExport resolves collection/selection/IDs/all targets and queues a background gallery export job.
func (s *Service) StartExport(ctx context.Context, req galleryschema.GalleryExportRequest) (*coordination.GalleryJob, error) {
	var filenamePrefix string
	var requestedCount int
	var payload map[string]any

	switch {
	case req.CollectionID != nil && *req.CollectionID != "":
		colID := *req.CollectionID
		col, err := s.gallery.GetGalleryCollection(ctx, colID)
		if err != nil {
			return nil, err
		}
		if col == nil {
			return nil, domainerr.New(http.StatusNotFound, "Collection not found")
		}
		cnt, err := s.gallery.GetGalleryCount(ctx, &gallerystore.Filters{CollectionID: colID})
		if err != nil {
			return nil, err
		}
		if cnt <= 0 && (col.AssetAlias == nil || *col.AssetAlias == "") {
			return nil, domainerr.New(http.StatusNotFound, "Collection is empty")
		}
		requestedCount = cnt
		filenamePrefix = "gpt-images-" + CollectionFilenameSlug(col.Name)
		payload = map[string]any{
			"ids":             nil,
			"filters":         map[string]any{"collection_id": colID},
			"filename_prefix": filenamePrefix,
			"collection":      map[string]any{"id": col.ID, "name": col.Name},
		}
	case req.SelectionToken != nil && *req.SelectionToken != "":
		filters, rawFilters, err := s.ResolveSelectionToken(ctx, *req.SelectionToken)
		if err != nil {
			return nil, err
		}
		cnt, err := s.gallery.GetGalleryCount(ctx, filters)
		if err != nil {
			return nil, err
		}
		if cnt <= 0 {
			return nil, domainerr.New(http.StatusNotFound, "Gallery entries not found")
		}
		requestedCount = cnt
		filenamePrefix = "gpt-images-selected"
		payload = map[string]any{
			"ids":             nil,
			"selection_token": *req.SelectionToken,
			"filters":         rawFilters,
			"filename_prefix": filenamePrefix,
		}
	case len(req.IDs) > 0:
		entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, req.IDs)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, domainerr.New(http.StatusNotFound, "Gallery entries not found")
		}
		requestedCount = len(req.IDs)
		filenamePrefix = "gpt-images-selected"
		payload = map[string]any{
			"ids":             req.IDs,
			"filename_prefix": filenamePrefix,
		}
	default:
		cnt, err := s.gallery.GetGalleryCount(ctx, nil)
		if err != nil {
			return nil, err
		}
		if cnt == 0 {
			hasAssets, aErr := s.gallery.HasAssetCollections(ctx)
			if aErr != nil {
				return nil, aErr
			}
			if !hasAssets {
				return nil, domainerr.New(http.StatusNotFound, "No images in gallery")
			}
		}
		requestedCount = cnt
		filenamePrefix = "gpt-images"
		payload = map[string]any{
			"ids":             nil,
			"filename_prefix": filenamePrefix,
		}
	}

	job, err := s.ReserveExportJob(ctx, filenamePrefix, requestedCount, payload)
	if err != nil {
		return nil, err
	}
	s.Kick(KindExport)
	return job, nil
}

// StartSync validates gallery non-emptiness and R2 configuration, then queues an R2 sync job.
func (s *Service) StartSync(ctx context.Context, req galleryschema.GallerySyncRequest) (*coordination.GalleryJob, error) {
	count, err := s.gallery.GetGalleryCount(ctx, nil)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, domainerr.New(http.StatusNotFound, "No images in gallery")
	}

	rawSettings, err := s.settings.LoadR2BackupSettings(ctx)
	if err != nil {
		return nil, err
	}
	cfg := s.cfgStore.Load()
	eff, err := r2.ResolveBackupSettings(ctx, cfg, rawSettings, true, true, nil)
	if err != nil {
		var cfgErr *r2.ConfigurationError
		if errors.As(err, &cfgErr) {
			return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: cfgErr.Message, Err: err}
		}
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: err.Error(), Err: err}
	}

	totalCount, err := s.gallery.CountGalleryR2SyncRows(ctx, eff.KeyPrefix, req.FullReconcile, "")
	if err != nil {
		return nil, err
	}
	job, err := s.ReserveSyncJob(ctx, totalCount, map[string]any{
		"full_reconcile": req.FullReconcile,
		"dry_run":        req.DryRun,
	})
	if err != nil {
		return nil, err
	}
	s.Kick(KindSync)
	return job, nil
}

// PrepareDirectDownload validates and transitions a queued direct-export job into preparing and loads export rows.
func (s *Service) PrepareDirectDownload(ctx context.Context, exportJobID string) ([]gallerystore.ExportRow, int, *coordination.GalleryJob, error) {
	galleryCount, err := s.gallery.GetGalleryCount(ctx, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	directJob, err := s.GetJob(ctx, KindExportDirect, exportJobID)
	if err != nil {
		return nil, 0, nil, err
	}
	if directJob.Status != "running" || directJob.Stage == nil || *directJob.Stage != "queued" {
		return nil, 0, nil, domainerr.New(http.StatusConflict, "Direct gallery export job is already active or finished")
	}

	if galleryCount == 0 {
		hasAssets, aErr := s.gallery.HasAssetCollections(ctx)
		if aErr != nil {
			return nil, 0, nil, aErr
		}
		if !hasAssets {
			errMsg := "No images in gallery"
			upd, _ := s.coord.UpdateGalleryJob(ctx, exportJobID, s.TerminalUpdate("error", "error", errMsg, &errMsg, nil), "", s.now().UTC(), "fail_direct_export_empty")
			if upd != nil {
				s.PublishJobSSE(upd)
			}
			return nil, 0, nil, domainerr.New(http.StatusNotFound, "No images in gallery")
		}
	}

	now := s.now().UTC()
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(now.Add(time.Duration(DirectExportSlotLeaseSeconds) * time.Second))
	updatedJob, err := s.coord.UpdateGalleryJob(ctx, exportJobID, map[string]any{
		"status":           "running",
		"stage":            "preparing",
		"message":          "Preparing gallery ZIP entries",
		"progress":         0,
		"requested_count":  galleryCount,
		"started_at":       nowStr,
		"lease_expires_at": expStr,
		"error":            nil,
	}, "", now, "prepare_direct_export_job")
	if err == nil && updatedJob != nil {
		directJob = updatedJob
		s.PublishJobSSE(directJob)
	}

	var rows []gallerystore.ExportRow
	if err := s.gallery.IterGalleryExportRows(ctx, nil, func(row gallerystore.ExportRow) error {
		rows = append(rows, row)
		return nil
	}); err != nil {
		errMsg := err.Error()
		upd, _ := s.coord.UpdateGalleryJob(context.Background(), exportJobID, s.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), "", s.now().UTC(), "fail_direct_export_iter")
		if upd != nil {
			s.PublishJobSSE(upd)
		}
		return nil, 0, nil, err
	}
	return rows, galleryCount, directJob, nil
}

// StageImportArchive reserves upload quota, streams archive to a temp file, validates contents, and queues an import job.
func (s *Service) StageImportArchive(ctx context.Context, archive io.Reader, uploadFilename, clientIP string) (*coordination.GalleryJob, error) {
	cfg := s.cfgStore.Load()
	reservationBytes := int64(max(0, cfg.ImportArchiveMaxMB)) * 1024 * 1024
	maxTotalBytes := int64(max(1, cfg.ImportTempReservationMaxMB)) * 1024 * 1024
	perIPLimit := max(1, cfg.ImportUploadsPerIPPerMinute)
	ttlSec := max(30, cfg.ImportUploadReservationTTLSeconds)

	reservationID := utils.NewCorrelationID()
	now := s.now().UTC()
	exp := now.Add(time.Duration(ttlSec) * time.Second)
	reserved, reason, err := s.coord.ReserveImportUploadCapacity(
		ctx, reservationID, clientIP, reservationBytes, maxTotalBytes, perIPLimit, exp, now,
	)
	if err != nil {
		return nil, err
	}
	if !reserved {
		if reason == "ip_rate" {
			return nil, domainerr.New(http.StatusTooManyRequests, "Too many import uploads from this IP")
		}
		return nil, domainerr.New(http.StatusTooManyRequests, "Import temporary storage is full")
	}

	importDir := TrustedJobDir(cfg, KindImport)
	var tempPath string
	committed := false
	defer func() {
		if !committed {
			_, _ = s.coord.ReleaseImportUploadReservation(context.Background(), reservationID, s.now().UTC())
			if tempPath != "" {
				_ = os.Remove(tempPath)
			}
		}
	}()

	var uploadedSize int64
	tempPath, uploadedSize, err = galleryarchive.StreamUploadToTempfile(archive, reservationBytes, importDir)
	if err != nil {
		return nil, err
	}
	_, _ = s.coord.ResizeImportUploadReservation(ctx, reservationID, uploadedSize, s.now().UTC())

	totalCount, err := galleryarchive.CountImportGalleryEntries(tempPath, cfg)
	if err != nil {
		return nil, err
	}
	if totalCount <= 0 {
		cols, cErr := galleryarchive.ReadArchiveCollections(tempPath, cfg)
		if cErr != nil {
			return nil, cErr
		}
		hasItems := false
		for _, c := range cols {
			if len(c.ImageIDs) > 0 {
				hasItems = true
				break
			}
		}
		if len(cols) == 0 || hasItems {
			return nil, domainerr.New(http.StatusBadRequest, "No importable images found")
		}
	}

	job, err := s.ReserveImportJob(ctx, tempPath, totalCount, map[string]any{
		"filename":       uploadFilename,
		"reservation_id": reservationID,
	})
	if err != nil {
		return nil, err
	}
	committed = true
	s.Kick(KindImport)
	return job, nil
}
