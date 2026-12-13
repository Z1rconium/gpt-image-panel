package galleryjobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

func missingBatchIDs(requested []string, entries []galleryschema.GalleryEntry) []string {
	found := make(map[string]bool, len(entries))
	for _, e := range entries {
		found[e.ID] = true
	}
	missing := make([]string, 0)
	for _, id := range requested {
		if !found[id] {
			missing = append(missing, id)
		}
	}
	return missing
}

// BatchDownloadPlan carries the preflight manifest, skipped entries, and slot
// reservation for a batch ZIP download.
type BatchDownloadPlan struct {
	Manifest       *galleryarchive.DirectExportManifest
	Skipped        []galleryarchive.SkippedEntry
	RequestedCount int64
	Slot           *coordination.GalleryJob
}

// BatchDelete deletes gallery images matching either a selection token or an explicit ID list.
func (s *Service) BatchDelete(ctx context.Context, req galleryschema.GalleryBatchRequest) (galleryschema.GalleryBatchResponse, error) {
	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := s.ResolveSelectionToken(ctx, *req.SelectionToken)
		if err != nil {
			return galleryschema.GalleryBatchResponse{}, err
		}
		deletedCount, deletedFiles, err := s.gallery.DeleteGalleryImagesByFilters(ctx, filters)
		if err != nil {
			return galleryschema.GalleryBatchResponse{}, err
		}
		if deletedCount == 0 {
			return galleryschema.GalleryBatchResponse{}, domainerr.New(http.StatusNotFound, "Gallery entries not found")
		}
		return galleryschema.GalleryBatchResponse{
			Status:         "ok",
			Count:          deletedCount,
			FileCount:      deletedFiles,
			RequestedCount: deletedCount,
			UpdatedCount:   deletedCount,
			MissingCount:   0,
			MissingIDs:     []string{},
		}, nil
	}

	entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, req.IDs)
	if err != nil {
		return galleryschema.GalleryBatchResponse{}, err
	}
	if len(entries) == 0 {
		return galleryschema.GalleryBatchResponse{}, domainerr.New(http.StatusNotFound, "Gallery entries not found")
	}
	miss := missingBatchIDs(req.IDs, entries)
	foundIDs := make([]string, len(entries))
	for i, e := range entries {
		foundIDs[i] = e.ID
	}
	deletedCount, deletedFiles, err := s.gallery.DeleteGalleryImages(ctx, foundIDs)
	if err != nil {
		return galleryschema.GalleryBatchResponse{}, err
	}
	return galleryschema.GalleryBatchResponse{
		Status:         "ok",
		Count:          deletedCount,
		FileCount:      deletedFiles,
		RequestedCount: len(req.IDs),
		UpdatedCount:   deletedCount,
		MissingCount:   len(miss),
		MissingIDs:     miss,
	}, nil
}

// BatchFavorite updates favorite state for gallery entries matching a selection token or ID list.
func (s *Service) BatchFavorite(ctx context.Context, req galleryschema.GalleryBatchFavoriteRequest) (galleryschema.GalleryBatchResponse, error) {
	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := s.ResolveSelectionToken(ctx, *req.SelectionToken)
		if err != nil {
			return galleryschema.GalleryBatchResponse{}, err
		}
		matched, err := s.gallery.UpdateGalleryEntriesFavoriteByFilters(ctx, filters, req.Favorite)
		if err != nil {
			return galleryschema.GalleryBatchResponse{}, err
		}
		if matched == 0 {
			return galleryschema.GalleryBatchResponse{}, domainerr.New(http.StatusNotFound, "Gallery entries not found")
		}
		return galleryschema.GalleryBatchResponse{
			Status:         "ok",
			Count:          matched,
			RequestedCount: matched,
			UpdatedCount:   matched,
			MissingCount:   0,
			MissingIDs:     []string{},
		}, nil
	}

	entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, req.IDs)
	if err != nil {
		return galleryschema.GalleryBatchResponse{}, err
	}
	if len(entries) == 0 {
		return galleryschema.GalleryBatchResponse{}, domainerr.New(http.StatusNotFound, "Gallery entries not found")
	}
	miss := missingBatchIDs(req.IDs, entries)
	foundIDs := make([]string, len(entries))
	for i, e := range entries {
		foundIDs[i] = e.ID
	}
	updatedCount, err := s.gallery.UpdateGalleryEntriesFavorite(ctx, foundIDs, req.Favorite)
	if err != nil {
		return galleryschema.GalleryBatchResponse{}, err
	}
	return galleryschema.GalleryBatchResponse{
		Status:         "ok",
		Count:          updatedCount,
		RequestedCount: len(req.IDs),
		UpdatedCount:   updatedCount,
		MissingCount:   len(miss),
		MissingIDs:     miss,
	}, nil
}

// PrepareBatchDownload resolves a selection and preflights exportable rows into a
// manifest temp file (never a full row slice, P1-7), then reserves a direct-export
// ZIP slot. On failure after the preflight the manifest is discarded here.
func (s *Service) PrepareBatchDownload(ctx context.Context, req galleryschema.GalleryBatchRequest) (*BatchDownloadPlan, error) {
	var source galleryarchive.ExportRowSource
	var skipped []galleryarchive.SkippedEntry
	var requestedCount int64

	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := s.ResolveSelectionToken(ctx, *req.SelectionToken)
		if err != nil {
			return nil, err
		}
		// Streamed preflight: matched count comes from the preflight pass.
		source = s.iterExportRowSource(ctx, filters)
	} else {
		entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, req.IDs)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, domainerr.New(http.StatusNotFound, "Gallery entries not found")
		}
		var rows []gallerystore.ExportRow
		rows, skipped = BuildSelectionSkippedAndRows(req.IDs, entries)
		requestedCount = int64(len(req.IDs))
		source = sliceExportRowSource(rows)
	}

	cfg := s.cfgStore.Load()
	manifest, err := galleryarchive.PreflightDirectExport(ctx, cfg, source, TrustedJobDir(cfg, KindExport), "batch-"+randomHex(8))
	if err != nil {
		return nil, err
	}
	if requestedCount <= 0 {
		requestedCount = manifest.MatchedCount
	}
	if manifest.MatchedCount == 0 {
		manifest.Discard()
		return nil, domainerr.New(http.StatusNotFound, "Gallery entries not found")
	}

	slot, err := s.ReserveDirectExportSlot(ctx, "gpt-images-selected", int(requestedCount), "preparing", "Preparing gallery ZIP entries", map[string]any{
		"filename_prefix": "gpt-images-selected",
	})
	if err != nil {
		manifest.Discard()
		return nil, err
	}
	return &BatchDownloadPlan{
		Manifest:       manifest,
		Skipped:        skipped,
		RequestedCount: requestedCount,
		Slot:           slot,
	}, nil
}

// StartBatchNodeImageUpload validates selection count and NodeImage credentials, then queues an upload job.
func (s *Service) StartBatchNodeImageUpload(ctx context.Context, req galleryschema.GalleryBatchRequest) (*coordination.GalleryJob, error) {
	var ids []string
	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := s.ResolveSelectionToken(ctx, *req.SelectionToken)
		if err != nil {
			return nil, err
		}
		cnt, err := s.gallery.GetGalleryCount(ctx, filters)
		if err != nil {
			return nil, err
		}
		if cnt > NodeImageBatchMax {
			detail := fmt.Sprintf("NodeImage batch upload supports at most %d images per request; selected %d. Please split the selection into smaller batches.", NodeImageBatchMax, cnt)
			return nil, domainerr.New(http.StatusUnprocessableEntity, detail)
		}
		if cnt > 0 {
			ids, err = s.gallery.GetGalleryIDs(ctx, filters)
			if err != nil {
				return nil, err
			}
		}
	} else {
		ids = req.IDs
	}

	if len(ids) > NodeImageBatchMax {
		detail := fmt.Sprintf("NodeImage batch upload supports at most %d images per request; selected %d. Please split the selection into smaller batches.", NodeImageBatchMax, len(ids))
		return nil, domainerr.New(http.StatusUnprocessableEntity, detail)
	}
	if len(ids) == 0 {
		return nil, domainerr.New(http.StatusNotFound, "Gallery entries not found")
	}
	entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, domainerr.New(http.StatusNotFound, "Gallery entries not found")
	}
	miss := missingBatchIDs(ids, entries)

	rawSettings, err := s.settings.LoadNodeImageSettings(ctx)
	if err != nil {
		return nil, err
	}
	cfg := s.cfgStore.Load()
	if _, err := nodeimage.ResolveSettings(cfg, rawSettings, true); err != nil {
		var cfgErr *nodeimage.ConfigurationError
		if errors.As(err, &cfgErr) {
			return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: cfgErr.Message, Err: err}
		}
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: err.Error(), Err: err}
	}

	job, err := s.ReserveNodeImageUploadJob(ctx, ids, miss)
	if err != nil {
		return nil, err
	}
	s.Kick(KindNodeImageUpload)
	return job, nil
}

// DeleteAllImages deletes every gallery entry and returns removed row and file counts.
func (s *Service) DeleteAllImages(ctx context.Context) (totalRows, deletedFiles int, err error) {
	return s.gallery.DeleteAllGalleryImages(ctx)
}

// DeleteImage deletes a single gallery entry by ID or returns 404 DomainError when absent.
func (s *Service) DeleteImage(ctx context.Context, imageID string) (int, error) {
	deleted, deletedFileCount, err := s.gallery.DeleteGalleryImage(ctx, imageID)
	if err != nil {
		return 0, err
	}
	if !deleted {
		return 0, domainerr.New(http.StatusNotFound, "Gallery entry not found")
	}
	return deletedFileCount, nil
}
