package routers

import (
	"image"
	_ "image/png"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
)

const (
	maxEditSourceImages = 16
	maxEditMaskBytes    = 4 * 1024 * 1024
	editInputLimitBytes = 50 * 1024 * 1024
	maskTooLargeDetail  = "Mask is too large. Max size is 4 MB."
)

// EditsHandler serves POST /api/edits and POST /api/edits/from-gallery/{image_id}.
type EditsHandler struct {
	cfgStore *config.Store
	jobs     *imagejobs.Service
}

// NewEditsHandler constructs an EditsHandler.
func NewEditsHandler(cfgStore *config.Store, jobs *imagejobs.Service) *EditsHandler {
	return &EditsHandler{cfgStore: cfgStore, jobs: jobs}
}

// EditImage handles POST /api/edits -> 202 GenerateJobResponse.
func (h *EditsHandler) EditImage(w http.ResponseWriter, r *http.Request) {
	h.handleEdit(w, r, "")
}

// EditFromGallery handles POST /api/edits/from-gallery/{image_id} -> 202 GenerateJobResponse.
func (h *EditsHandler) EditFromGallery(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	h.handleEdit(w, r, imageID)
}

func (h *EditsHandler) handleEdit(w http.ResponseWriter, r *http.Request, galleryPrimaryID string) {
	var form *multipart.Form
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		if err := r.ParseForm(); err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Invalid form data", nil)
			return
		}
		form = &multipart.Form{Value: r.Form}
	} else {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Invalid multipart form data", nil)
			return
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		form = r.MultipartForm
	}

	req, errDetail, errStatus := parseEditRequestFromMultipart(form)
	if errStatus != 0 {
		code := ""
		if errStatus == http.StatusUnprocessableEntity {
			code = "validation_error"
		}
		writeRouteError(w, r, h.cfgStore, errStatus, code, errDetail, nil)
		return
	}

	var staged []imagejobs.EditImageSource
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr && len(staged) > 0 {
			imagejobs.CleanupEditSources(staged)
		}
	}()

	markupSrc, err := h.readUploadMarkup(form)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if markupSrc != nil {
		staged = append(staged, *markupSrc)
	}

	maskSrc, err := h.readUploadMask(form)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if maskSrc != nil {
		staged = append(staged, *maskSrc)
	}

	refIDs := extractReferenceImageIDs(form)
	if galleryPrimaryID != "" {
		filtered := refIDs[:0]
		for _, id := range refIDs {
			if id != galleryPrimaryID {
				filtered = append(filtered, id)
			}
		}
		refIDs = filtered
	}

	uploads := collectFileHeaders(form, "image", "image[]")
	hasGalleryPrimary := galleryPrimaryID != ""
	totalPre := len(uploads) + len(refIDs)
	if hasGalleryPrimary {
		totalPre++
	}
	if totalPre > maxEditSourceImages {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "At most 16 edit source images are supported.", nil)
		return
	}
	if totalPre == 0 {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "Upload image is required.", nil)
		return
	}

	maskDim := sniffMaskDimensions(maskSrc)
	var sources []imagejobs.EditImageSource

	if hasGalleryPrimary {
		prim, gerr := h.jobs.ReadGalleryEditSource(r.Context(), galleryPrimaryID, maskDim)
		if gerr != nil {
			writeServiceError(w, r, h.cfgStore, gerr)
			return
		}
		sources = append(sources, prim)
		staged = append(staged, prim)
		if len(uploads) > 0 {
			upSrcs, uerr := h.readUploadSources(uploads, nil)
			if uerr != nil {
				writeServiceError(w, r, h.cfgStore, uerr)
				return
			}
			sources = append(sources, upSrcs...)
			staged = append(staged, upSrcs...)
		}
		if len(refIDs) > 0 {
			refSrcs, rerr := h.jobs.ReadGalleryReferenceEditSources(r.Context(), refIDs, nil)
			if rerr != nil {
				writeServiceError(w, r, h.cfgStore, rerr)
				return
			}
			sources = append(sources, refSrcs...)
			staged = append(staged, refSrcs...)
		}
	} else if len(uploads) > 0 {
		upSrcs, uerr := h.readUploadSources(uploads, maskDim)
		if uerr != nil {
			writeServiceError(w, r, h.cfgStore, uerr)
			return
		}
		sources = append(sources, upSrcs...)
		staged = append(staged, upSrcs...)
		if len(refIDs) > 0 {
			refSrcs, rerr := h.jobs.ReadGalleryReferenceEditSources(r.Context(), refIDs, nil)
			if rerr != nil {
				writeServiceError(w, r, h.cfgStore, rerr)
				return
			}
			sources = append(sources, refSrcs...)
			staged = append(staged, refSrcs...)
		}
	} else {
		refSrcs, rerr := h.jobs.ReadGalleryReferenceEditSources(r.Context(), refIDs, maskDim)
		if rerr != nil {
			writeServiceError(w, r, h.cfgStore, rerr)
			return
		}
		sources = append(sources, refSrcs...)
		staged = append(staged, refSrcs...)
	}

	if len(sources) == 0 {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "Upload image is required.", nil)
		return
	}
	if len(sources) > maxEditSourceImages {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "At most 16 edit source images are supported.", nil)
		return
	}

	resp, err := h.jobs.QueueImageEdit(r.Context(), req, &imagejobs.EditInputs{
		Sources: sources,
		Mask:    maskSrc,
		Markup:  markupSrc,
	})
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	cleanupOnErr = false
	middleware.WriteJSON(w, http.StatusAccepted, resp)
}

func parseOptionalFormBool(name string, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: name + " must be a boolean"}
	}
}

func parseEditRequestFromMultipart(mf *multipart.Form) (*generation.EditRequest, string, int) {
	obj := map[string]any{
		"model": "", // FastAPI defaults Form("") -> empty so preset default_model applies
	}
	if mf != nil {
		strVal := func(key string) (string, bool) {
			vals := mf.Value[key]
			if len(vals) == 0 {
				return "", false
			}
			return vals[len(vals)-1], true
		}
		if v, ok := strVal("prompt"); ok {
			obj["prompt"] = v
		}
		for _, k := range []string{"size", "model", "quality", "output_format", "background"} {
			if v, ok := strVal(k); ok {
				obj[k] = v
			}
		}
		for _, k := range []string{"complexity", "response_format", "webhook_url", "api_preset_id", "safety_identifier"} {
			if v, ok := strVal(k); ok && strings.TrimSpace(v) != "" {
				obj[k] = v
			}
		}
		for _, k := range []string{"n", "frame_count", "frame_duration_ms", "output_compression"} {
			if v, ok := strVal(k); ok {
				if k != "n" && strings.TrimSpace(v) == "" {
					continue
				}
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil {
					return nil, k + " - Input should be a valid integer", http.StatusUnprocessableEntity
				}
				obj[k] = n
			}
		}
		if v, ok := strVal("paste_back"); ok {
			b, err := parseOptionalFormBool("paste_back", v)
			if err != nil {
				return nil, err.Error(), http.StatusUnprocessableEntity
			}
			obj["paste_back"] = b
		}
	}
	req, err := generation.ParseEditObject(obj)
	if err != nil {
		return nil, err.Error(), http.StatusUnprocessableEntity
	}
	return req, "", 0
}

func collectFileHeaders(mf *multipart.Form, keys ...string) []*multipart.FileHeader {
	if mf == nil {
		return nil
	}
	var out []*multipart.FileHeader
	for _, k := range keys {
		out = append(out, mf.File[k]...)
	}
	return out
}

func extractReferenceImageIDs(mf *multipart.Form) []string {
	if mf == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, k := range []string{"reference_image_id", "reference_image_id[]"} {
		for _, raw := range mf.Value[k] {
			trimmed := strings.TrimSpace(raw)
			if trimmed != "" && !seen[trimmed] {
				seen[trimmed] = true
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func resolveUploadContentType(fh *multipart.FileHeader) string {
	ct := strings.TrimSpace(fh.Header.Get("Content-Type"))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if strings.HasPrefix(strings.ToLower(ct), "image/") {
		return strings.ToLower(ct)
	}
	return media.ImageContentTypeForFilename(fh.Filename)
}

func isRasterImageUpload(fh *multipart.FileHeader) bool {
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if !media.ImageFileExtensions[ext] {
		return false
	}
	ct := resolveUploadContentType(fh)
	return ct != "image/svg+xml" && strings.HasPrefix(ct, "image/") && ct != "application/octet-stream"
}

func (h *EditsHandler) readUploadSources(uploads []*multipart.FileHeader, orientationMaskSize *[2]int) ([]imagejobs.EditImageSource, error) {
	cfg := h.cfgStore.Load()
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	var out []imagejobs.EditImageSource
	for i, fh := range uploads {
		if !isRasterImageUpload(fh) {
			imagejobs.CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Upload must be an image file."}
		}
		f, err := fh.Open()
		if err != nil {
			imagejobs.CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Failed to read uploaded image", Err: err}
		}
		var maskDim *[2]int
		if i == 0 {
			maskDim = orientationMaskSize
		}
		fname := fh.Filename
		if fname == "" {
			fname = "image.png"
		}
		src, serr := h.jobs.CopyEditSourceStreamToTemp(
			f,
			fname,
			resolveUploadContentType(fh),
			"Uploaded image is empty.",
			"Uploaded image is too large. Max size is "+strconv.Itoa(maxMB)+" MB.",
			"Failed to read uploaded image",
			0,
			true,
			maskDim,
			"",
		)
		_ = f.Close()
		if serr != nil {
			imagejobs.CleanupEditSources(out)
			return nil, serr
		}
		out = append(out, src)
	}
	return out, nil
}

func (h *EditsHandler) readUploadMask(mf *multipart.Form) (*imagejobs.EditImageSource, error) {
	if mf == nil {
		return nil, nil
	}
	vals := mf.File["mask"]
	if len(vals) == 0 {
		return nil, nil
	}
	if len(vals) > 1 {
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Only one mask is supported."}
	}
	fh := vals[0]
	if !isRasterImageUpload(fh) || resolveUploadContentType(fh) != "image/png" {
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Mask must be a PNG file."}
	}
	f, err := fh.Open()
	if err != nil {
		return nil, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Failed to read mask upload", Err: err}
	}
	defer f.Close()
	fname := fh.Filename
	if fname == "" {
		fname = "mask.png"
	}
	src, err := h.jobs.CopyEditSourceStreamToTemp(
		f,
		fname,
		"image/png",
		"Mask file is empty.",
		maskTooLargeDetail,
		"Failed to read mask upload",
		maxEditMaskBytes,
		false,
		nil,
		"",
	)
	if err != nil {
		return nil, err
	}
	src.Role = "mask"
	return &src, nil
}

func (h *EditsHandler) readUploadMarkup(mf *multipart.Form) (*imagejobs.EditImageSource, error) {
	if mf == nil {
		return nil, nil
	}
	vals := mf.File["markup"]
	if len(vals) == 0 {
		return nil, nil
	}
	if len(mf.File["mask"]) > 0 {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Mask and markup cannot be combined"}
	}
	if len(vals) != 1 {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload one PNG markup layer"}
	}
	fh := vals[0]
	f, err := fh.Open()
	if err != nil {
		return nil, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Failed to read markup", Err: err}
	}
	defer f.Close()
	cfg := h.cfgStore.Load()
	maxBytes := int64(editInputLimitBytes - 1)
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		cfgCap := int64(cfg.MaxFileSizeMB) * 1024 * 1024
		if cfgCap < maxBytes {
			maxBytes = cfgCap
		}
	}
	fname := fh.Filename
	if fname == "" {
		fname = "markup.png"
	}
	src, err := h.jobs.CopyEditSourceStreamToTemp(
		f,
		fname,
		"image/png",
		"Markup is empty",
		"Markup must be smaller than 50 MiB",
		"Failed to read markup",
		maxBytes,
		true,
		nil,
		"",
	)
	if err != nil {
		return nil, err
	}
	src.Role = "markup"
	return &src, nil
}

func sniffMaskDimensions(mask *imagejobs.EditImageSource) *[2]int {
	if mask == nil || mask.TempPath == "" {
		return nil
	}
	f, err := os.Open(mask.TempPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil
	}
	d := [2]int{cfg.Width, cfg.Height}
	return &d
}
