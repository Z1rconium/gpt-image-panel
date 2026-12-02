package routers

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/cdn"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

const (
	immutableGalleryCacheControl = "private, max-age=31536000, immutable"
	privateGalleryCacheControl   = "private, no-store"
	svgSandboxCSP                = "sandbox; default-src 'none'; style-src 'unsafe-inline'"
)

// FilesOption customizes FilesHandler behavior.
type FilesOption func(*FilesHandler)

// WithOnMissingThumbnail registers a hook invoked when a gallery thumbnail request 404s.
func WithOnMissingThumbnail(fn func(filename string)) FilesOption {
	return func(h *FilesHandler) {
		h.onMissingThumb = fn
	}
}

// FilesHandler serves /api/image/{filename}, /api/thumb/{filename}, and /api/download/{filename}.
type FilesHandler struct {
	cfgStore       *config.Store
	gallery        *gallerystore.Store
	nowFn          func() time.Time
	onMissingThumb func(filename string)
}

// NewFilesHandler constructs a FilesHandler.
func NewFilesHandler(cfgStore *config.Store, gallery *gallerystore.Store, opts ...FilesOption) *FilesHandler {
	h := &FilesHandler{
		cfgStore: cfgStore,
		gallery:  gallery,
		nowFn:    time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// ServeImage handles GET /api/image/{filename}.
func (h *FilesHandler) ServeImage(w http.ResponseWriter, r *http.Request) {
	h.serveImageFile(w, r, false)
}

// DownloadImage handles GET /api/download/{filename}.
func (h *FilesHandler) DownloadImage(w http.ResponseWriter, r *http.Request) {
	h.serveImageFile(w, r, true)
}

func (h *FilesHandler) serveImageFile(w http.ResponseWriter, r *http.Request, download bool) {
	filename := r.PathValue("filename")
	path, ok, err := h.gallery.ResolveGalleryImagePath(r.Context(), filename)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Image not found", nil)
		return
	}

	baseName := filepath.Base(path)
	mediaType := media.ImageContentTypeForFilename(baseName)
	cfg := h.cfgStore.Load()

	headers := w.Header()
	headers.Set("Cache-Control", immutableGalleryCacheControl)
	headers.Set("X-Content-Type-Options", "nosniff")
	if mediaType == "image/svg+xml" {
		headers.Set("Content-Security-Policy", svgSandboxCSP)
	}

	if cfg.EnableNginxAccelRedirect {
		headers.Set("Content-Type", mediaType)
		headers.Set("X-Accel-Redirect", "/_protected/images/"+cdn.QuotePathSegment(baseName))
		if download {
			headers.Set("Content-Disposition", downloadContentDisposition(baseName, h.nowFn().UTC()))
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	f, err := os.Open(path)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Image not found", nil)
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Image not found", nil)
		return
	}

	headers.Set("Content-Type", mediaType)
	if download {
		headers.Set("Content-Disposition", downloadContentDisposition(baseName, h.nowFn().UTC()))
	}
	http.ServeContent(w, r, baseName, info.ModTime(), f)
}

// ServeThumbnail handles GET /api/thumb/{filename}.
func (h *FilesHandler) ServeThumbnail(w http.ResponseWriter, r *http.Request) {
	filename := r.PathValue("filename")
	path, ok, enqueued, err := h.gallery.ResolveGalleryThumbnailPathWithEnqueue(r.Context(), filename)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !ok {
		if enqueued && h.onMissingThumb != nil {
			h.onMissingThumb(filename)
		}
		writeRouteError(
			w, r, h.cfgStore, http.StatusNotFound, "", "Thumbnail not found",
			http.Header{"Cache-Control": []string{privateGalleryCacheControl}},
		)
		return
	}

	baseName := filepath.Base(path)
	cfg := h.cfgStore.Load()
	headers := w.Header()
	headers.Set("Cache-Control", immutableGalleryCacheControl)
	headers.Set("Content-Type", media.ThumbnailContentType)

	if cfg.EnableNginxAccelRedirect {
		headers.Set("X-Accel-Redirect", "/_protected/thumbs/"+cdn.QuotePathSegment(baseName))
		w.WriteHeader(http.StatusOK)
		return
	}

	f, err := os.Open(path)
	if err != nil {
		writeRouteError(
			w, r, h.cfgStore, http.StatusNotFound, "", "Thumbnail not found",
			http.Header{"Cache-Control": []string{privateGalleryCacheControl}},
		)
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeRouteError(
			w, r, h.cfgStore, http.StatusNotFound, "", "Thumbnail not found",
			http.Header{"Cache-Control": []string{privateGalleryCacheControl}},
		)
		return
	}

	http.ServeContent(w, r, baseName, info.ModTime(), f)
}

func downloadContentDisposition(filename string, now time.Time) string {
	ext := strings.TrimPrefix(filepath.Ext(filename), ".")
	if ext == "" {
		ext = "png"
	}
	name := fmt.Sprintf("gpt-image-%s.%s", now.UTC().Format("20060102_150405"), ext)
	return fmt.Sprintf(`attachment; filename="%s"`, name)
}
