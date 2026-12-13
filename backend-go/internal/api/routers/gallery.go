package routers

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	nodeimageschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

// GalleryOption customizes GalleryHandler construction.
type GalleryOption func(*GalleryHandler)

// WithGallerySettings attaches settings.Store for single-image NodeImage uploads.
func WithGallerySettings(s *settingsstore.Store) GalleryOption {
	return func(h *GalleryHandler) { h.settings = s }
}

// WithGalleryNodeImageClient overrides NodeImage HTTP client (used in tests).
func WithGalleryNodeImageClient(c *nodeimage.Client) GalleryOption {
	return func(h *GalleryHandler) { h.nodeImageClient = c }
}

// GalleryHandler serves gallery and collection endpoints.
type GalleryHandler struct {
	cfgStore        *config.Store
	gallery         *gallerystore.Store
	settings        *settingsstore.Store
	nodeImageClient *nodeimage.Client
	metrics         *observability.MetricsStore
	logger          *slog.Logger
}

// NewGalleryHandler constructs a GalleryHandler.
func NewGalleryHandler(
	cfgStore *config.Store,
	gallery *gallerystore.Store,
	metrics *observability.MetricsStore,
	logger *slog.Logger,
	opts ...GalleryOption,
) *GalleryHandler {
	h := &GalleryHandler{
		cfgStore:        cfgStore,
		gallery:         gallery,
		metrics:         metrics,
		logger:          logger,
		nodeImageClient: nodeimage.NewClient("", nil),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

func boolPtrToFilterInt(v *bool) *int {
	if v == nil {
		return nil
	}
	if *v {
		one := 1
		return &one
	}
	zero := 0
	return &zero
}

func strPtrVal(v *string) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(*v)
}

func (h *GalleryHandler) executeGalleryQuery(
	w http.ResponseWriter,
	r *http.Request,
	req galleryschema.GallerySearchRequest,
) {
	dateFrom, err := gallerystore.NormalizeGalleryDateFilter(req.DateFrom, false)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "", err.Error(), nil)
		return
	}
	dateTo, err := gallerystore.NormalizeGalleryDateFilter(req.DateTo, true)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "", err.Error(), nil)
		return
	}

	filters := &gallerystore.Filters{
		Prompt:       strPtrVal(req.Prompt),
		Model:        strPtrVal(req.Model),
		Preset:       strPtrVal(req.Preset),
		Size:         strPtrVal(req.Size),
		DateFrom:     dateFrom,
		DateTo:       dateTo,
		Favorite:     boolPtrToFilterInt(req.Favorite),
		MaskOnly:     boolPtrToFilterInt(req.MaskOnly),
		CollectionID: strPtrVal(req.CollectionID),
	}

	started := time.Now()
	res, err := h.gallery.GetGalleryPage(r.Context(), gallerystore.PageOptions{
		Page:                 req.Page,
		PageSize:             req.PageSize,
		Filters:              filters,
		IncludeTotalBytes:    req.IncludeTotalBytes,
		IncludeCounts:        req.IncludeCounts,
		IncludeFilterOptions: req.IncludeFilterOptions,
		Cursor:               strPtrVal(req.Cursor),
		Direction:            req.Direction,
	})
	if err != nil {
		if errors.Is(err, gallerystore.ErrInvalidCursorDirection) ||
			errors.Is(err, gallerystore.ErrCursorRequired) ||
			errors.Is(err, gallerystore.ErrInvalidCursor) {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", err.Error(), nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}

	elapsedMs := float64(time.Since(started).Nanoseconds()) / 1e6
	if h.metrics != nil {
		h.metrics.Increment("gallery.requests", 1)
		h.metrics.ObserveMs("gallery.request", elapsedMs)
		h.metrics.ObserveMs("gallery.db_query", res.QueryElapsedMs)
		for k, v := range res.TimingsMs {
			if strings.HasSuffix(k, "_ms") {
				h.metrics.ObserveMs("gallery."+strings.TrimSuffix(k, "_ms"), v)
			}
		}
	}

	cfg := h.cfgStore.Load()
	if elapsedMs >= cfg.SlowGalleryQueryMs {
		if h.metrics != nil {
			h.metrics.Increment("gallery.slow_queries", 1)
			h.metrics.Increment("sqlite.slow_queries", 1)
		}
		if h.logger != nil {
			promptHash := ""
			if filters.Prompt != "" {
				sum := sha256.Sum256([]byte(filters.Prompt))
				promptHash = hex.EncodeToString(sum[:])
			}
			h.logger.Warn("Slow /api/gallery query",
				slog.Float64("elapsed_ms", elapsedMs),
				slog.Float64("db_query_ms", res.QueryElapsedMs),
				slog.Int("page", res.Response.Page),
				slog.Int("page_size", res.Response.PageSize),
				slog.Int("total", res.Response.Total),
				slog.Bool("cursor", strPtrVal(req.Cursor) != ""),
				slog.String("direction", req.Direction),
				slog.Bool("prompt_present", filters.Prompt != ""),
				slog.Int("prompt_len", len(filters.Prompt)),
				slog.String("prompt_hash", promptHash),
			)
		}
	}

	// A4: the legacy gallery.request covered the query only and stopped
	// before JSON encoding; encode and response-end are separate stages on
	// the same monotonic timeline so a slow disk and a slow encode can be
	// told apart in one response specimen.
	encodeStarted := time.Now()
	middleware.WriteJSON(w, http.StatusOK, res.Response)
	if h.metrics != nil {
		h.metrics.ObserveMs("gallery.response_encode", float64(time.Since(encodeStarted).Nanoseconds())/1e6)
		h.metrics.ObserveMs("gallery.request_total", float64(time.Since(started).Nanoseconds())/1e6)
	}
}

// List handles GET /api/gallery.
func (h *GalleryHandler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	errs := &validate.ValidationErrors{}

	page := int(validate.ParseQueryInt(q, "page", 1, 1, 0, true, false, errs))
	pageSize := int(validate.ParseQueryInt(q, "page_size", 9, 1, 100, true, true, errs))
	prompt := validate.ParseQueryOptionalString(q, "prompt", 4000, errs)
	model := validate.ParseQueryOptionalString(q, "model", 200, errs)
	preset := validate.ParseQueryOptionalString(q, "preset", 200, errs)
	size := validate.ParseQueryOptionalString(q, "size", 40, errs)
	dateFrom := validate.ParseQueryOptionalString(q, "date_from", 0, errs)
	dateTo := validate.ParseQueryOptionalString(q, "date_to", 0, errs)
	favorite := validate.ParseQueryOptionalBool(q, "favorite", errs)
	maskOnly := validate.ParseQueryOptionalBool(q, "mask_only", errs)
	collectionID := validate.ParseQueryOptionalString(q, "collection_id", 128, errs)
	includeTotalBytes := validate.ParseQueryBool(q, "include_total_bytes", false, errs)
	includeCounts := validate.ParseQueryBool(q, "include_counts", true, errs)
	includeFilterOptions := validate.ParseQueryBool(q, "include_filter_options", true, errs)
	cursor := validate.ParseQueryOptionalString(q, "cursor", 512, errs)
	directionPtr := validate.ParseQueryOptionalString(q, "direction", 0, errs)
	direction := "next"
	if directionPtr != nil {
		direction = *directionPtr
	}

	if errs.HasErrors() {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", errs.Detail(), nil)
		return
	}
	if prompt != nil && *prompt != "" {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "", "Prompt search requires POST JSON", nil)
		return
	}

	h.executeGalleryQuery(w, r, galleryschema.GallerySearchRequest{
		Prompt:               nil,
		Model:                model,
		Preset:               preset,
		Size:                 size,
		DateFrom:             dateFrom,
		DateTo:               dateTo,
		Favorite:             favorite,
		MaskOnly:             maskOnly,
		CollectionID:         collectionID,
		Page:                 page,
		PageSize:             pageSize,
		IncludeTotalBytes:    includeTotalBytes,
		IncludeCounts:        includeCounts,
		IncludeFilterOptions: includeFilterOptions,
		Cursor:               cursor,
		Direction:            direction,
	})
}

// Search handles POST /api/gallery/search.
func (h *GalleryHandler) Search(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := galleryschema.DecodeGallerySearchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	h.executeGalleryQuery(w, r, req)
}

// ThumbnailStatuses handles POST /api/gallery/thumbnails/status.
func (h *GalleryHandler) ThumbnailStatuses(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := galleryschema.DecodeGalleryThumbnailStatusRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}

	entries, err := h.gallery.GetGalleryEntriesByIDs(r.Context(), req.IDs)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	states := make([]galleryschema.GalleryThumbnailState, len(entries))
	for i, e := range entries {
		states[i] = galleryschema.GalleryThumbnailState{
			ID:                e.ID,
			ThumbnailFilename: e.ThumbnailFilename,
			ThumbnailURL:      e.ThumbnailURL,
			ThumbnailStatus:   e.ThumbnailStatus,
		}
	}
	middleware.WriteJSON(w, http.StatusOK, states)
}

// Detail handles GET /api/gallery/{image_id}.
func (h *GalleryHandler) Detail(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	entry, err := h.gallery.GetGalleryEntry(r.Context(), imageID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if entry == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entry not found", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, entry)
}

// ListCollections handles GET /api/gallery/collections.
func (h *GalleryHandler) ListCollections(w http.ResponseWriter, r *http.Request) {
	collections, err := h.gallery.ListGalleryCollections(r.Context())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, collections)
}

// CollectionReferences handles GET /api/gallery/collections/{collection_id}/references.
func (h *GalleryHandler) CollectionReferences(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collection_id")
	data, err := h.gallery.ListCollectionReferenceEntries(r.Context(), collectionID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if data == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection not found", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, data)
}

// ImageCollections handles GET /api/gallery/{image_id}/collections.
func (h *GalleryHandler) ImageCollections(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	entry, err := h.gallery.GetGalleryEntry(r.Context(), imageID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if entry == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Image not found", nil)
		return
	}
	ids, err := h.gallery.GetGalleryImageCollectionIDs(r.Context(), imageID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryschema.GalleryImageCollectionsResponse{
		ImageID:       imageID,
		CollectionIDs: ids,
	})
}

// UpdateFavorite handles PATCH /api/gallery/{image_id}/favorite.
func (h *GalleryHandler) UpdateFavorite(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := galleryschema.DecodeGalleryFavoriteRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	entry, err := h.gallery.UpdateGalleryFavorite(r.Context(), imageID, req.Favorite)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if entry == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entry not found", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, entry)
}

// UploadNodeImage handles POST /api/gallery/{image_id}/nodeimage-upload.
func (h *GalleryHandler) UploadNodeImage(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	entry, err := h.gallery.GetGalleryEntry(r.Context(), imageID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if entry == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entry not found", nil)
		return
	}
	cfg := h.cfgStore.Load()
	path, ok := media.SafeImagePathForConfig(cfg, entry.Filename)
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Image file not found", nil)
		return
	}
	if err := galleryjobs.InspectNodeImageFile(path); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if h.settings == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	rawSettings, err := h.settings.LoadNodeImageSettings(r.Context())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	eff, err := nodeimage.ResolveSettings(cfg, rawSettings, true)
	if err != nil {
		var cfgErr *nodeimage.ConfigurationError
		if errors.As(err, &cfgErr) {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", cfgErr.Message, nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", err.Error(), nil)
		return
	}

	res, err := h.nodeImageClient.UploadImageFile(r.Context(), path, entry.Filename, eff)
	if err != nil {
		var authErr *nodeimage.AuthError
		var upErr *nodeimage.UploadError
		var cfgErr *nodeimage.ConfigurationError
		var pathErr *os.PathError
		switch {
		case errors.As(err, &authErr):
			detail := redaction.RedactSensitiveText(authErr.Message, cfg.ActiveSecretValues()...)
			writeRouteError(w, r, h.cfgStore, http.StatusBadGateway, "", detail, nil)
		case errors.As(err, &upErr):
			detail := redaction.RedactSensitiveText(upErr.Message, cfg.ActiveSecretValues()...)
			writeRouteError(w, r, h.cfgStore, http.StatusBadGateway, "", detail, nil)
		case errors.As(err, &cfgErr):
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", cfgErr.Message, nil)
		case errors.As(err, &pathErr) || errors.Is(err, os.ErrPermission):
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Image file could not be read", nil)
		default:
			writeRouteError(w, r, h.cfgStore, http.StatusBadGateway, "", "Failed to upload image to NodeImage", nil)
		}
		return
	}
	middleware.WriteJSON(w, http.StatusOK, nodeimageschema.NodeImageUploadResponse{
		URL:      res.URL,
		Markdown: res.Markdown,
	})
}
