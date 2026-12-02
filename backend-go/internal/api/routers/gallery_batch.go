package routers

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

// GalleryBatchHandler serves selection-token, batch gallery ops, and gallery delete routes.
type GalleryBatchHandler struct {
	cfgStore     *config.Store
	gallery      *gallerystore.Store
	settings     *settingsstore.Store
	jobs         *galleryjobs.Service
	onKickFileGC func()
}

// NewGalleryBatchHandler constructs a GalleryBatchHandler.
func NewGalleryBatchHandler(
	cfgStore *config.Store,
	gallery *gallerystore.Store,
	settings *settingsstore.Store,
	jobs *galleryjobs.Service,
	onKickFileGC func(),
) *GalleryBatchHandler {
	return &GalleryBatchHandler{
		cfgStore:     cfgStore,
		gallery:      gallery,
		settings:     settings,
		jobs:         jobs,
		onKickFileGC: onKickFileGC,
	}
}

func missingIDs(requested []string, entries []galleryschema.GalleryEntry) []string {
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

// CreateSelectionToken handles POST /api/gallery/batch/selection-tokens.
func (h *GalleryBatchHandler) CreateSelectionToken(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := galleryschema.DecodeGallerySelectionTokenRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	resp, err := h.jobs.CreateSelectionToken(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusCreated, resp)
}

// DeleteBatch handles POST /api/gallery/batch/delete.
func (h *GalleryBatchHandler) DeleteBatch(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}

	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := h.jobs.ResolveSelectionToken(r.Context(), *req.SelectionToken)
		if err != nil {
			writeServiceError(w, r, h.cfgStore, err)
			return
		}
		deletedCount, deletedFiles, err := h.gallery.DeleteGalleryImagesByFilters(r.Context(), filters)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if deletedCount == 0 {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
			return
		}
		if h.onKickFileGC != nil {
			h.onKickFileGC()
		}
		middleware.WriteJSON(w, http.StatusOK, galleryschema.GalleryBatchResponse{
			Status:         "ok",
			Count:          deletedCount,
			FileCount:      deletedFiles,
			RequestedCount: deletedCount,
			UpdatedCount:   deletedCount,
			MissingCount:   0,
			MissingIDs:     []string{},
		})
		return
	}

	entries, err := h.gallery.GetGalleryEntriesByIDs(r.Context(), req.IDs)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if len(entries) == 0 {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
		return
	}
	miss := missingIDs(req.IDs, entries)
	foundIDs := make([]string, len(entries))
	for i, e := range entries {
		foundIDs[i] = e.ID
	}
	deletedCount, deletedFiles, err := h.gallery.DeleteGalleryImages(r.Context(), foundIDs)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if h.onKickFileGC != nil {
		h.onKickFileGC()
	}
	middleware.WriteJSON(w, http.StatusOK, galleryschema.GalleryBatchResponse{
		Status:         "ok",
		Count:          deletedCount,
		FileCount:      deletedFiles,
		RequestedCount: len(req.IDs),
		UpdatedCount:   deletedCount,
		MissingCount:   len(miss),
		MissingIDs:     miss,
	})
}

// UpdateBatchFavorite handles PATCH /api/gallery/batch/favorite.
func (h *GalleryBatchHandler) UpdateBatchFavorite(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchFavoriteRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}

	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := h.jobs.ResolveSelectionToken(r.Context(), *req.SelectionToken)
		if err != nil {
			writeServiceError(w, r, h.cfgStore, err)
			return
		}
		matched, err := h.gallery.UpdateGalleryEntriesFavoriteByFilters(r.Context(), filters, req.Favorite)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if matched == 0 {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
			return
		}
		middleware.WriteJSON(w, http.StatusOK, galleryschema.GalleryBatchResponse{
			Status:         "ok",
			Count:          matched,
			RequestedCount: matched,
			UpdatedCount:   matched,
			MissingCount:   0,
			MissingIDs:     []string{},
		})
		return
	}

	entries, err := h.gallery.GetGalleryEntriesByIDs(r.Context(), req.IDs)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if len(entries) == 0 {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
		return
	}
	miss := missingIDs(req.IDs, entries)
	foundIDs := make([]string, len(entries))
	for i, e := range entries {
		foundIDs[i] = e.ID
	}
	updatedCount, err := h.gallery.UpdateGalleryEntriesFavorite(r.Context(), foundIDs, req.Favorite)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryschema.GalleryBatchResponse{
		Status:         "ok",
		Count:          updatedCount,
		RequestedCount: len(req.IDs),
		UpdatedCount:   updatedCount,
		MissingCount:   len(miss),
		MissingIDs:     miss,
	})
}

// DownloadBatch handles POST /api/gallery/batch/download.
func (h *GalleryBatchHandler) DownloadBatch(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}

	var rows []gallerystore.ExportRow
	var skipped []galleryarchive.SkippedEntry
	var requestedCount int64

	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := h.jobs.ResolveSelectionToken(r.Context(), *req.SelectionToken)
		if err != nil {
			writeServiceError(w, r, h.cfgStore, err)
			return
		}
		if err := h.gallery.IterGalleryExportRows(r.Context(), filters, func(row gallerystore.ExportRow) error {
			rows = append(rows, row)
			return nil
		}); err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if len(rows) == 0 {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
			return
		}
		requestedCount = int64(len(rows))
	} else {
		entries, err := h.gallery.GetGalleryEntriesByIDs(r.Context(), req.IDs)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if len(entries) == 0 {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
			return
		}
		rows, skipped = galleryjobs.BuildSelectionSkippedAndRows(req.IDs, entries)
		requestedCount = int64(len(req.IDs))
	}

	slot, err := h.jobs.ReserveDirectExportSlot(r.Context(), "gpt-images-selected", int(requestedCount), "preparing", "Preparing gallery ZIP entries", map[string]any{
		"filename_prefix": "gpt-images-selected",
	})
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.jobs.StreamDirectExportZip(r.Context(), w, rows, "gpt-images-selected", galleryarchive.ExportOptions{
		RequestedCount: requestedCount,
		InitialSkipped: skipped,
	}, slot, true)
}

// UploadBatchNodeImage handles POST /api/gallery/batch/nodeimage-upload.
func (h *GalleryBatchHandler) UploadBatchNodeImage(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}

	var ids []string
	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := h.jobs.ResolveSelectionToken(r.Context(), *req.SelectionToken)
		if err != nil {
			writeServiceError(w, r, h.cfgStore, err)
			return
		}
		cnt, err := h.gallery.GetGalleryCount(r.Context(), filters)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if cnt > galleryjobs.NodeImageBatchMax {
			detail := fmt.Sprintf("NodeImage batch upload supports at most %d images per request; selected %d. Please split the selection into smaller batches.", galleryjobs.NodeImageBatchMax, cnt)
			writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "", detail, nil)
			return
		}
		if cnt > 0 {
			ids, err = h.gallery.GetGalleryIDs(r.Context(), filters)
			if err != nil {
				writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
				return
			}
		}
	} else {
		ids = req.IDs
	}

	if len(ids) > galleryjobs.NodeImageBatchMax {
		detail := fmt.Sprintf("NodeImage batch upload supports at most %d images per request; selected %d. Please split the selection into smaller batches.", galleryjobs.NodeImageBatchMax, len(ids))
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "", detail, nil)
		return
	}

	if len(ids) == 0 {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
		return
	}
	entries, err := h.gallery.GetGalleryEntriesByIDs(r.Context(), ids)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if len(entries) == 0 {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
		return
	}
	miss := missingIDs(ids, entries)

	rawSettings, err := h.settings.LoadNodeImageSettings(r.Context())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	cfg := h.cfgStore.Load()
	if _, err := nodeimage.ResolveSettings(cfg, rawSettings, true); err != nil {
		var cfgErr *nodeimage.ConfigurationError
		if errors.As(err, &cfgErr) {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", cfgErr.Message, nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", err.Error(), nil)
		return
	}

	job, err := h.jobs.ReserveNodeImageUploadJob(r.Context(), ids, miss)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.jobs.Kick(galleryjobs.KindNodeImageUpload)
	middleware.WriteJSON(w, http.StatusAccepted, galleryjobs.BuildNodeImagePayload(job))
}

// DeleteAll handles DELETE /api/gallery.
func (h *GalleryBatchHandler) DeleteAll(w http.ResponseWriter, r *http.Request) {
	total, deletedCount, err := h.gallery.DeleteAllGalleryImages(r.Context())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if h.onKickFileGC != nil {
		h.onKickFileGC()
	}
	middleware.WriteJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": fmt.Sprintf("Deleted %d image file(s) and %d gallery entries", deletedCount, total),
	})
}

// DeleteItem handles DELETE /api/gallery/{image_id}.
func (h *GalleryBatchHandler) DeleteItem(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	deleted, deletedFileCount, err := h.gallery.DeleteGalleryImage(r.Context(), imageID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !deleted {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entry not found", nil)
		return
	}
	if h.onKickFileGC != nil {
		h.onKickFileGC()
	}
	middleware.WriteJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"message": fmt.Sprintf("Deleted gallery entry and %d image file(s)", deletedFileCount),
	})
}
