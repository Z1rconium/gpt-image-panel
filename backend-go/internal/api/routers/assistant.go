package routers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
)

// AssistantHandler serves the 16 HTTP routes under /api/assistant/*.
type AssistantHandler struct {
	cfgStore *config.Store
	svc      *assistantsvc.Service
}

// NewAssistantHandler constructs an AssistantHandler.
func NewAssistantHandler(cfgStore *config.Store, svc *assistantsvc.Service) *AssistantHandler {
	return &AssistantHandler{cfgStore: cfgStore, svc: svc}
}

func validateTargetLanguageBinary(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "en", true
	}
	if v == "en" || v == "zh-CN" {
		return v, true
	}
	return "", false
}

// assistantUpload holds the streamed result of reading one assistant image
// upload: collected form values plus the image bytes or a deferred error.
// handled reports that the streaming parse already wrote the response.
type assistantUpload struct {
	vals      url.Values
	data      []byte
	fname     string
	ct        string
	errStatus int
	errMsg    string
	handled   bool
}

// assistantMultipartFileFields is the file field the assistant upload routes consume.
var assistantMultipartFileFields = map[string]bool{"image": true}

// readAssistantUploadImage streams the multipart body and spools the first
// "image" file part directly into memory under maxBytes+1 (P1-10), replacing
// the ParseMultipartForm spool copy and second full read. An over-limit part
// is drained rather than buffered in full; its 413 is reported through
// errStatus after the caller's target_language/prompt checks, matching the
// previous validation order.
func (h *AssistantHandler) readAssistantUploadImage(w http.ResponseWriter, r *http.Request) assistantUpload {
	dl := newFormReadDeadlines(w, h.cfgStore.Load())
	defer dl.clear()

	mr, err := r.MultipartReader()
	if err != nil {
		return assistantUpload{errStatus: http.StatusBadRequest, errMsg: "Invalid multipart form data"}
	}
	cfg := h.cfgStore.Load()
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	maxBytes := int64(maxMB) * 1024 * 1024

	out := assistantUpload{vals: make(url.Values)}
	var (
		imageSeen bool
		overSize  bool
		overValue bool
		rawCT     string
	)
	visit := func(_ context.Context, _ string, filename, contentType string, _ textproto.MIMEHeader, body io.Reader) error {
		if imageSeen {
			// Only the first image part is used, matching files[0]; the rest
			// are drained without buffering.
			_, _ = io.Copy(io.Discard, body)
			return nil
		}
		imageSeen = true
		out.fname = filename
		rawCT = contentType
		data, rerr := io.ReadAll(io.LimitReader(body, maxBytes+1))
		if rerr != nil {
			return rerr
		}
		if int64(len(data)) > maxBytes {
			// Drain the remainder of the over-limit part instead of buffering
			// it; the violation is reported after the caller's value checks.
			overSize = true
			_, _ = io.Copy(io.Discard, body)
			return nil
		}
		out.data = data
		out.ct = resolveUploadContentTypeMeta(filename, contentType)
		return nil
	}

	vals, perr := streamMultipartForm(r, mr, dl, assistantMultipartFileFields, func() { overValue = true }, visit)
	if perr != nil {
		writeMultipartParseError(w, r, h.cfgStore, perr)
		return assistantUpload{handled: true}
	}
	dl.clear()
	out.vals = vals

	// Deferred checks in the previous order: presence, classification, size,
	// emptiness; the new value bound is reported last so the old contract
	// statuses keep their precedence.
	if !imageSeen {
		return assistantUpload{vals: vals, errStatus: http.StatusUnprocessableEntity, errMsg: "Field required"}
	}
	ext := strings.ToLower(filepath.Ext(out.fname))
	if ext == ".svg" || !IsRasterImageUploadMeta(out.fname, rawCT) {
		return assistantUpload{vals: vals, errStatus: http.StatusBadRequest, errMsg: "Upload must be a supported raster image file"}
	}
	if overSize {
		return assistantUpload{vals: vals, errStatus: http.StatusRequestEntityTooLarge, errMsg: "Uploaded image is too large. Max size is " + strconv.Itoa(maxMB) + " MB"}
	}
	if len(out.data) == 0 {
		return assistantUpload{vals: vals, errStatus: http.StatusBadRequest, errMsg: "Uploaded image is empty"}
	}
	if strings.TrimSpace(out.fname) == "" {
		out.fname = "image"
	}
	if overValue {
		return assistantUpload{vals: vals, errStatus: http.StatusRequestEntityTooLarge, errMsg: "Request body too large"}
	}
	return out
}

// Health handles POST /api/assistant/health.
func (h *AssistantHandler) Health(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	var draft *settingsschema.AIAssistantSettingsRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		decoded, decErr := settingsschema.DecodeAIAssistantSettingsRequest(raw, h.cfgStore.Load())
		if decErr != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", decErr.Error(), nil)
			return
		}
		draft = decoded
	}
	middleware.WriteJSON(w, http.StatusOK, h.svc.AssistantHealth(r.Context(), draft))
}

// Models handles POST /api/assistant/models.
func (h *AssistantHandler) Models(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := assistantschema.DecodeAssistantModelsRequest(raw, h.cfgStore.Load())
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.ListAssistantModels(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	middleware.WriteJSON(w, http.StatusOK, res)
}

// RewritePrompt handles POST /api/assistant/prompt/rewrite.
func (h *AssistantHandler) RewritePrompt(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := assistantschema.DecodeAssistantPromptRewriteRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.RewritePrompt(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// CheckPrompt handles POST /api/assistant/prompt/check.
func (h *AssistantHandler) CheckPrompt(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := assistantschema.DecodeAssistantPromptCheckRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.CheckPrompt(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// PromptVariants handles POST /api/assistant/prompt/variants.
func (h *AssistantHandler) PromptVariants(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := assistantschema.DecodeAssistantPromptVariantsRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.PromptVariants(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// RecommendParams handles POST /api/assistant/generate/recommend-params.
func (h *AssistantHandler) RecommendParams(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := assistantschema.DecodeAssistantRecommendParamsRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.RecommendGenerateParams(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// DiagnoseJob handles POST /api/assistant/jobs/{job_id}/diagnose.
func (h *AssistantHandler) DiagnoseJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("job_id")
	res, err := h.svc.DiagnoseJob(r.Context(), jobID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// PlanEdit handles POST /api/assistant/edit/plan.
func (h *AssistantHandler) PlanEdit(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := assistantschema.DecodeAssistantEditPlanRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.PlanEdit(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// UploadedImagePrompt handles POST /api/assistant/image/prompt.
func (h *AssistantHandler) UploadedImagePrompt(w http.ResponseWriter, r *http.Request) {
	up := h.readAssistantUploadImage(w, r)
	if up.handled {
		return
	}
	lang, ok := validateTargetLanguageBinary(formValuePreferred(up.vals, r, "target_language"))
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "target_language must be 'en' or 'zh-CN'", nil)
		return
	}
	if up.errStatus != 0 {
		code := ""
		if up.errStatus == http.StatusUnprocessableEntity {
			code = "validation_error"
		}
		writeRouteError(w, r, h.cfgStore, up.errStatus, code, up.errMsg, nil)
		return
	}
	res, err := h.svc.PromptFromUploadedImage(r.Context(), up.data, up.fname, up.ct, lang)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// OptimizeUploadedImagePrompt handles POST /api/assistant/image/prompt/optimize.
func (h *AssistantHandler) OptimizeUploadedImagePrompt(w http.ResponseWriter, r *http.Request) {
	up := h.readAssistantUploadImage(w, r)
	if up.handled {
		return
	}
	lang, ok := validateTargetLanguageBinary(formValuePreferred(up.vals, r, "target_language"))
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "target_language must be 'en' or 'zh-CN'", nil)
		return
	}
	prompt := formValuePreferred(up.vals, r, "prompt")
	nRunes := len([]rune(prompt))
	if nRunes < 1 || nRunes > imagemodels.MaxPromptChars {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "prompt must be between 1 and 32000 characters", nil)
		return
	}
	if up.errStatus != 0 {
		code := ""
		if up.errStatus == http.StatusUnprocessableEntity {
			code = "validation_error"
		}
		writeRouteError(w, r, h.cfgStore, up.errStatus, code, up.errMsg, nil)
		return
	}
	res, err := h.svc.OptimizeUploadedImagePrompt(r.Context(), up.data, up.fname, up.ct, prompt, lang)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// GetGalleryMetadata handles GET /api/assistant/gallery/{image_id}/metadata.
func (h *AssistantHandler) GetGalleryMetadata(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	res, err := h.svc.GetGalleryMetadata(r.Context(), imageID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// DescribeGalleryImage handles POST /api/assistant/gallery/{image_id}/describe.
func (h *AssistantHandler) DescribeGalleryImage(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	res, err := h.svc.DescribeGalleryImage(r.Context(), imageID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// PromptGalleryImage handles POST /api/assistant/gallery/{image_id}/prompt.
func (h *AssistantHandler) PromptGalleryImage(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	lang, ok := validateTargetLanguageBinary(r.URL.Query().Get("target_language"))
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "target_language must be 'en' or 'zh-CN'", nil)
		return
	}
	res, err := h.svc.PromptGalleryImage(r.Context(), imageID, lang)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// AnalyzeGalleryImage handles POST /api/assistant/gallery/{image_id}/analyze.
func (h *AssistantHandler) AnalyzeGalleryImage(w http.ResponseWriter, r *http.Request) {
	imageID := r.PathValue("image_id")
	lang, ok := validateTargetLanguageBinary(r.URL.Query().Get("target_language"))
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "target_language must be 'en' or 'zh-CN'", nil)
		return
	}
	res, err := h.svc.AnalyzeGalleryImage(r.Context(), imageID, lang)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// BatchAnalyzeGallery handles POST /api/assistant/gallery/batch/analyze (202).
func (h *AssistantHandler) BatchAnalyzeGallery(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, vErrs := assistantschema.DecodeAssistantGalleryBatchAnalyzeRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.BatchAnalyzeGallery(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, res)
}

// GetBatchAnalyzeJob handles GET /api/assistant/gallery/batch/analyze/{job_id}.
func (h *AssistantHandler) GetBatchAnalyzeJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("job_id")
	res, err := h.svc.GetBatchAnalyzeJob(r.Context(), jobID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// StreamBatchAnalyzeJob handles GET /api/assistant/gallery/batch/analyze/{job_id}/events (SSE).
func (h *AssistantHandler) StreamBatchAnalyzeJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("job_id")
	clientIP := middleware.ClientIPFromContext(r.Context())
	if err := h.svc.StreamBatchAnalyzeJob(r.Context(), jobID, clientIP, w); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
	}
}
