package routers

import (
	"fmt"
	"net/http"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
)

// GalleryBatchHandler serves selection-token, batch gallery ops, and gallery delete routes.
type GalleryBatchHandler struct {
	cfgStore     *config.Store
	jobs         *galleryjobs.Service
	onKickFileGC func()
}

// NewGalleryBatchHandler constructs a GalleryBatchHandler.
func NewGalleryBatchHandler(
	cfgStore *config.Store,
	jobs *galleryjobs.Service,
	onKickFileGC func(),
) *GalleryBatchHandler {
	return &GalleryBatchHandler{
		cfgStore:     cfgStore,
		jobs:         jobs,
		onKickFileGC: onKickFileGC,
	}
}

// CreateSelectionToken handles POST /api/gallery/batch/selection-tokens.
func (h *GalleryBatchHandler) CreateSelectionToken(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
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
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	resp, err := h.jobs.BatchDelete(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if h.onKickFileGC != nil {
		h.onKickFileGC()
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// UpdateBatchFavorite handles PATCH /api/gallery/batch/favorite.
func (h *GalleryBatchHandler) UpdateBatchFavorite(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchFavoriteRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	resp, err := h.jobs.BatchFavorite(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// DownloadBatch handles POST /api/gallery/batch/download.
func (h *GalleryBatchHandler) DownloadBatch(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	plan, err := h.jobs.PrepareBatchDownload(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	defer plan.Manifest.Discard()
	h.jobs.StreamDirectExportZip(r.Context(), w, plan.Manifest, "gpt-images-selected", galleryarchive.ExportOptions{
		RequestedCount: plan.RequestedCount,
		InitialSkipped: plan.Skipped,
	}, plan.Slot, true)
}

// UploadBatchNodeImage handles POST /api/gallery/batch/nodeimage-upload.
func (h *GalleryBatchHandler) UploadBatchNodeImage(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := galleryschema.DecodeGalleryBatchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	job, err := h.jobs.StartBatchNodeImageUpload(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, galleryjobs.BuildNodeImagePayload(job))
}

// DeleteAll handles DELETE /api/gallery.
func (h *GalleryBatchHandler) DeleteAll(w http.ResponseWriter, r *http.Request) {
	total, deletedCount, err := h.jobs.DeleteAllImages(r.Context())
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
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
	deletedFileCount, err := h.jobs.DeleteImage(r.Context(), r.PathValue("image_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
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
