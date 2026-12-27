package routers

import (
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
)

// EditsHandler serves POST /api/edits and POST /api/edits/from-gallery/{image_id}.
type EditsHandler struct {
	cfgStore *config.Store
	jobs     *imagejobs.Service
}

// resolveUploadContentTypeMeta classifies raw multipart part metadata through
// the imagejobs rules (P1-10); the FileHeader-based helper was dropped with
// the ParseMultipartForm migration.
func resolveUploadContentTypeMeta(filename, contentType string) string {
	return imagejobs.ResolveUploadContentTypeMeta(filename, contentType)
}

// IsRasterImageUploadMeta reports whether raw part metadata names an accepted
// raster image upload.
func IsRasterImageUploadMeta(filename, contentType string) bool {
	return imagejobs.IsRasterImageUploadMeta(filename, contentType)
}

// NewEditsHandler constructs an EditsHandler.
func NewEditsHandler(cfgStore *config.Store, jobs *imagejobs.Service) *EditsHandler {
	return &EditsHandler{cfgStore: cfgStore, jobs: jobs}
}

// editsMultipartFileFields are the multipart file fields the edit flow stages.
var editsMultipartFileFields = map[string]bool{"image": true, "image[]": true, "mask": true, "markup": true}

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
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		h.handleEditUrlencoded(w, r, galleryPrimaryID)
		return
	}
	h.handleEditMultipart(w, r, galleryPrimaryID)
}

// handleEditUrlencoded keeps the plain form path: ParseForm under read
// deadlines, then the same value parsing and gallery-source staging through
// PrepareEditInputs (no uploaded file parts exist on this path).
func (h *EditsHandler) handleEditUrlencoded(w http.ResponseWriter, r *http.Request, galleryPrimaryID string) {
	dl := newFormReadDeadlines(w, h.cfgStore.Load())
	if err := r.ParseForm(); err != nil {
		dl.clear()
		abortMultipartParse(r)
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Invalid form data", nil)
		return
	}
	dl.clear()

	req, errDetail, errStatus := parseEditRequestFromValues(r.Form)
	if errStatus != 0 {
		writeEditValueError(w, r, h.cfgStore, errStatus, errDetail)
		return
	}
	inputs, err := h.jobs.PrepareEditInputs(r.Context(), &multipart.Form{Value: r.Form}, galleryPrimaryID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.finishEdit(w, r, req, inputs)
}

// handleEditMultipart streams the multipart body (P1-10): each file part is
// written exactly once into its edit-source staging file, bounded by the
// pre-enqueue upload reservation, instead of ParseMultipartForm's spool and
// second copy. Field order is free; validation runs in dependency order in
// EditUploadStaging.Finish.
func (h *EditsHandler) handleEditMultipart(w http.ResponseWriter, r *http.Request, galleryPrimaryID string) {
	dl := newFormReadDeadlines(w, h.cfgStore.Load())
	defer dl.clear()

	mr, err := r.MultipartReader()
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Invalid multipart form data", nil)
		return
	}

	// Reserve staging bytes before the first part is written. Content-Length
	// only seeds the estimate; streamed bytes are counted and the reservation
	// grows under the pending-edit-source budget.
	uploadRes, rerr := h.jobs.AcquireEditUploadReservation(r.Context(), r.ContentLength)
	if rerr != nil {
		dl.clear()
		abortMultipartParse(r)
		writeServiceError(w, r, h.cfgStore, rerr)
		return
	}
	defer uploadRes.Release()

	staging := h.jobs.NewEditUploadStaging(uploadRes)
	defer staging.Cleanup()

	vals, perr := streamMultipartForm(r, mr, dl, editsMultipartFileFields, staging.SetValueTooLarge,
		func(ctx context.Context, field, filename, contentType string, _ textproto.MIMEHeader, body io.Reader) error {
			return staging.StageFilePart(ctx, field, filename, contentType, body)
		})
	if perr != nil {
		writeMultipartParseError(w, r, h.cfgStore, perr)
		return
	}
	dl.clear()

	req, errDetail, errStatus := parseEditRequestFromValues(vals)
	if errStatus != 0 {
		writeEditValueError(w, r, h.cfgStore, errStatus, errDetail)
		return
	}
	if staging.ValueTooLarge() {
		// An over-bound value part was dropped during the parse; reject rather
		// than silently continue without it.
		middleware.WriteBodyLimitError(w, http.StatusRequestEntityTooLarge, "Request body too large")
		return
	}

	inputs, err := staging.Finish(r.Context(), galleryPrimaryID, extractReferenceIDsFromValues(vals))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.finishEdit(w, r, req, inputs)
}

func (h *EditsHandler) finishEdit(w http.ResponseWriter, r *http.Request, req *generation.EditRequest, inputs *imagejobs.EditInputs) {
	if inputs != nil && inputs.UploadReservation != nil {
		// Successful enqueue hands the row off atomically; failure releases it.
		defer inputs.UploadReservation.Release()
	}
	resp, err := h.jobs.QueueImageEdit(r.Context(), req, inputs)
	if err != nil {
		imagejobs.CleanupEditSources(inputs.AllSources())
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, resp)
}

func writeEditValueError(w http.ResponseWriter, r *http.Request, cfgStore *config.Store, errStatus int, errDetail string) {
	code := ""
	if errStatus == http.StatusUnprocessableEntity {
		code = "validation_error"
	}
	writeRouteError(w, r, cfgStore, errStatus, code, errDetail, nil)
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

func parseEditRequestFromValues(vals url.Values) (*generation.EditRequest, string, int) {
	obj := map[string]any{
		"model": "", // FastAPI defaults Form("") -> empty so preset default_model applies
	}
	strVal := func(key string) (string, bool) {
		vs := vals[key]
		if len(vs) == 0 {
			return "", false
		}
		return vs[len(vs)-1], true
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
	req, err := generation.ParseEditObject(obj)
	if err != nil {
		return nil, err.Error(), http.StatusUnprocessableEntity
	}
	return req, "", 0
}

// extractReferenceIDsFromValues mirrors extractMultipartReferenceIDs over
// streamed value parts: both key forms, arrival order, deduplicated.
func extractReferenceIDsFromValues(vals url.Values) []string {
	seen := make(map[string]bool)
	var out []string
	for _, k := range []string{"reference_image_id", "reference_image_id[]"} {
		for _, raw := range vals[k] {
			trimmed := strings.TrimSpace(raw)
			if trimmed != "" && !seen[trimmed] {
				seen[trimmed] = true
				out = append(out, trimmed)
			}
		}
	}
	return out
}
