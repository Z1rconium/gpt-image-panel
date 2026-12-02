package routers

import (
	"bytes"
	"io"
	"net/http"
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

func (h *AssistantHandler) readAssistantUploadImage(r *http.Request) ([]byte, string, string, int, string) {
	if r.MultipartForm == nil {
		return nil, "", "", http.StatusUnprocessableEntity, "Image upload is required"
	}
	files := r.MultipartForm.File["image"]
	if len(files) == 0 {
		return nil, "", "", http.StatusUnprocessableEntity, "Field required"
	}
	fh := files[0]
	ext := strings.ToLower(filepath.Ext(fh.Filename))
	if ext == ".svg" || !isRasterImageUpload(fh) {
		return nil, "", "", http.StatusBadRequest, "Upload must be a supported raster image file"
	}
	cfg := h.cfgStore.Load()
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	maxBytes := int64(maxMB) * 1024 * 1024

	f, err := fh.Open()
	if err != nil {
		return nil, "", "", http.StatusBadRequest, "Failed to read uploaded image"
	}
	defer func() { _ = f.Close() }()

	data, rerr := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if rerr != nil {
		return nil, "", "", http.StatusBadRequest, "Failed to read uploaded image"
	}
	if int64(len(data)) > maxBytes {
		return nil, "", "", http.StatusRequestEntityTooLarge, "Uploaded image is too large. Max size is " + strconv.Itoa(maxMB) + " MB"
	}
	if len(data) == 0 {
		return nil, "", "", http.StatusBadRequest, "Uploaded image is empty"
	}
	fname := fh.Filename
	if strings.TrimSpace(fname) == "" {
		fname = "image"
	}
	return data, fname, resolveUploadContentType(fh), 0, ""
}

// Health handles POST /api/assistant/health.
func (h *AssistantHandler) Health(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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

// RewritePrompt handles POST /api/assistant/prompt/rewrite.
func (h *AssistantHandler) RewritePrompt(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Invalid multipart form data", nil)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	lang, ok := validateTargetLanguageBinary(r.FormValue("target_language"))
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "target_language must be 'en' or 'zh-CN'", nil)
		return
	}
	imgBytes, fname, ct, errStatus, errMsg := h.readAssistantUploadImage(r)
	if errStatus != 0 {
		code := ""
		if errStatus == http.StatusUnprocessableEntity {
			code = "validation_error"
		}
		writeRouteError(w, r, h.cfgStore, errStatus, code, errMsg, nil)
		return
	}
	res, err := h.svc.PromptFromUploadedImage(r.Context(), imgBytes, fname, ct, lang)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// OptimizeUploadedImagePrompt handles POST /api/assistant/image/prompt/optimize.
func (h *AssistantHandler) OptimizeUploadedImagePrompt(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Invalid multipart form data", nil)
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	lang, ok := validateTargetLanguageBinary(r.FormValue("target_language"))
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "target_language must be 'en' or 'zh-CN'", nil)
		return
	}
	prompt := r.FormValue("prompt")
	nRunes := len([]rune(prompt))
	if nRunes < 1 || nRunes > imagemodels.MaxPromptChars {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "prompt must be between 1 and 32000 characters", nil)
		return
	}
	imgBytes, fname, ct, errStatus, errMsg := h.readAssistantUploadImage(r)
	if errStatus != 0 {
		code := ""
		if errStatus == http.StatusUnprocessableEntity {
			code = "validation_error"
		}
		writeRouteError(w, r, h.cfgStore, errStatus, code, errMsg, nil)
		return
	}
	res, err := h.svc.OptimizeUploadedImagePrompt(r.Context(), imgBytes, fname, ct, prompt, lang)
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
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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
