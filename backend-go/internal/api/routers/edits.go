package routers

import (
	"mime/multipart"
	"net/http"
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

	inputs, err := h.jobs.PrepareEditInputs(r.Context(), form, galleryPrimaryID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}

	resp, err := h.jobs.QueueImageEdit(r.Context(), req, inputs)
	if err != nil {
		imagejobs.CleanupEditSources(inputs.AllSources())
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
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

func resolveUploadContentType(fh *multipart.FileHeader) string {
	return imagejobs.ResolveUploadContentType(fh)
}

func isRasterImageUpload(fh *multipart.FileHeader) bool {
	return imagejobs.IsRasterImageUpload(fh)
}
