package routers

import (
	"errors"
	"net/http"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

// CollectionsHandler serves the 7 P3 collection write endpoints.
type CollectionsHandler struct {
	cfgStore *config.Store
	gallery  *gallerystore.Store
	jobs     *galleryjobs.Service
}

// NewCollectionsHandler constructs a CollectionsHandler.
func NewCollectionsHandler(cfgStore *config.Store, gallery *gallerystore.Store, jobs *galleryjobs.Service) *CollectionsHandler {
	return &CollectionsHandler{cfgStore: cfgStore, gallery: gallery, jobs: jobs}
}

// CreateCollection handles POST /api/gallery/collections.
func (h *CollectionsHandler) CreateCollection(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := galleryschema.DecodeGalleryCollectionCreateRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	created, err := h.gallery.CreateGalleryCollection(r.Context(), req.Name, nil)
	if err != nil {
		if errors.Is(err, gallerystore.ErrCollectionNameConflict) {
			writeRouteError(w, r, h.cfgStore, http.StatusConflict, "", err.Error(), nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusCreated, created)
}

// ReorderCollections handles PUT /api/gallery/collections/order.
func (h *CollectionsHandler) ReorderCollections(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	ids, vErrs := galleryschema.DecodeIDOrderRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	list, valid, err := h.gallery.ReorderGalleryCollections(r.Context(), ids)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !valid {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "", "ids must list every collection exactly once", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, list)
}

// UpdateCollection handles PATCH /api/gallery/collections/{collection_id}.
func (h *CollectionsHandler) UpdateCollection(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collection_id")
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := galleryschema.DecodeGalleryCollectionUpdateRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	updated, err := h.gallery.UpdateGalleryCollection(r.Context(), collectionID, req.Name, req.IsDefault, req.AssetAlias, req.AssetAliasSet)
	if err != nil {
		if errors.Is(err, gallerystore.ErrCollectionNameConflict) || errors.Is(err, gallerystore.ErrCollectionAliasConflict) {
			writeRouteError(w, r, h.cfgStore, http.StatusConflict, "", err.Error(), nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if updated == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection not found", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, updated)
}

// DeleteCollection handles DELETE /api/gallery/collections/{collection_id}.
func (h *CollectionsHandler) DeleteCollection(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collection_id")
	deleted, err := h.gallery.DeleteGalleryCollection(r.Context(), collectionID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !deleted {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection not found", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ReorderCollectionItems handles PUT /api/gallery/collections/{collection_id}/items/order.
func (h *CollectionsHandler) ReorderCollectionItems(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collection_id")
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	ids, vErrs := galleryschema.DecodeIDOrderRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	col, exists, validPerm, err := h.gallery.ReorderGalleryCollectionItems(r.Context(), collectionID, ids)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !exists {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection not found", nil)
		return
	}
	if !validPerm {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "", "ids must list every collection item exactly once", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, col)
}

func (h *CollectionsHandler) changeCollectionItems(w http.ResponseWriter, r *http.Request, add bool) {
	collectionID := r.PathValue("collection_id")
	existing, err := h.gallery.GetGalleryCollection(r.Context(), collectionID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if existing == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection not found", nil)
		return
	}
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

	var changed int
	if req.SelectionToken != nil && *req.SelectionToken != "" {
		filters, _, err := h.jobs.ResolveSelectionToken(r.Context(), *req.SelectionToken)
		if err != nil {
			writeServiceError(w, r, h.cfgStore, err)
			return
		}
		if add {
			changed, err = h.gallery.AddGalleryCollectionItemsByFilters(r.Context(), collectionID, filters)
		} else {
			changed, err = h.gallery.RemoveGalleryCollectionItemsByFilters(r.Context(), collectionID, filters)
		}
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
	} else {
		if add {
			changed, err = h.gallery.AddGalleryCollectionItems(r.Context(), collectionID, req.IDs)
		} else {
			changed, err = h.gallery.RemoveGalleryCollectionItems(r.Context(), collectionID, req.IDs)
		}
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
	}

	updated, err := h.gallery.GetGalleryCollection(r.Context(), collectionID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if updated == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection not found", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryschema.GalleryCollectionItemsResponse{
		Collection:   *updated,
		ChangedCount: changed,
	})
}

// AddCollectionItems handles POST /api/gallery/collections/{collection_id}/items.
func (h *CollectionsHandler) AddCollectionItems(w http.ResponseWriter, r *http.Request) {
	h.changeCollectionItems(w, r, true)
}

// RemoveCollectionItems handles POST /api/gallery/collections/{collection_id}/items/remove.
func (h *CollectionsHandler) RemoveCollectionItems(w http.ResponseWriter, r *http.Request) {
	h.changeCollectionItems(w, r, false)
}
