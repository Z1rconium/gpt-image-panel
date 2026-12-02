package assistant

import (
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

var (
	allowedTargetLanguages       = []string{"en", "zh-CN", "same"}
	allowedBinaryTargetLanguages = []string{"en", "zh-CN"}
	allowedPromptCheckSeverities = []string{"error", "warning", "info"}
)

// AssistantHealthResponse mirrors AssistantHealthResponse in app/schemas/assistant.py.
type AssistantHealthResponse struct {
	Status     string `json:"status"`
	Message    string `json:"message"`
	Model      string `json:"model"`
	DurationMs int    `json:"duration_ms"`
	StatusCode *int   `json:"status_code"`
}

// AssistantPromptRewriteRequest mirrors AssistantPromptRewriteRequest.
type AssistantPromptRewriteRequest struct {
	Prompt         string  `json:"prompt"`
	Instruction    string  `json:"instruction"`
	TargetLanguage string  `json:"target_language"`
	APIPath        *string `json:"api_path"`
	Model          *string `json:"model"`
	Size           *string `json:"size"`
	Quality        *string `json:"quality"`
	OutputFormat   *string `json:"output_format"`
}

// AssistantPromptRewriteResponse mirrors AssistantPromptRewriteResponse.
type AssistantPromptRewriteResponse struct {
	RewrittenPrompt string   `json:"rewritten_prompt"`
	Warnings        []string `json:"warnings"`
	Model           string   `json:"model"`
	DurationMs      int      `json:"duration_ms"`
}

// AssistantPromptCheckRequest mirrors AssistantPromptCheckRequest.
type AssistantPromptCheckRequest struct {
	Prompt       string  `json:"prompt"`
	APIPath      *string `json:"api_path"`
	Model        *string `json:"model"`
	Size         *string `json:"size"`
	Quality      *string `json:"quality"`
	OutputFormat *string `json:"output_format"`
}

// AssistantPromptCheckIssue mirrors one issue item in AssistantPromptCheckResponse.
type AssistantPromptCheckIssue struct {
	Severity   string `json:"severity"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion"`
}

// AssistantPromptCheckResponse mirrors AssistantPromptCheckResponse.
type AssistantPromptCheckResponse struct {
	Score      int                         `json:"score"`
	Summary    string                      `json:"summary"`
	Issues     []AssistantPromptCheckIssue `json:"issues"`
	Warnings   []string                    `json:"warnings"`
	Model      string                      `json:"model"`
	DurationMs int                         `json:"duration_ms"`
}

// AssistantPromptVariantsRequest mirrors AssistantPromptVariantsRequest.
type AssistantPromptVariantsRequest struct {
	Prompt         string  `json:"prompt"`
	Instruction    string  `json:"instruction"`
	Count          int     `json:"count"`
	TargetLanguage string  `json:"target_language"`
	APIPath        *string `json:"api_path"`
	Model          *string `json:"model"`
	Size           *string `json:"size"`
	Quality        *string `json:"quality"`
	OutputFormat   *string `json:"output_format"`
}

// AssistantPromptVariant mirrors one variant entry in AssistantPromptVariantsResponse.
type AssistantPromptVariant struct {
	Title  string `json:"title"`
	Prompt string `json:"prompt"`
	Angle  string `json:"angle"`
}

// AssistantPromptVariantsResponse mirrors AssistantPromptVariantsResponse.
type AssistantPromptVariantsResponse struct {
	Variants   []AssistantPromptVariant `json:"variants"`
	Warnings   []string                 `json:"warnings"`
	Model      string                   `json:"model"`
	DurationMs int                      `json:"duration_ms"`
}

// AssistantRecommendParamsRequest mirrors AssistantRecommendParamsRequest.
type AssistantRecommendParamsRequest struct {
	Prompt              string  `json:"prompt"`
	APIPath             *string `json:"api_path"`
	CurrentModel        *string `json:"current_model"`
	CurrentSize         *string `json:"current_size"`
	CurrentQuality      *string `json:"current_quality"`
	CurrentOutputFormat *string `json:"current_output_format"`
	CurrentN            *int    `json:"current_n"`
}

// AssistantRecommendParamsResponse mirrors AssistantRecommendParamsResponse.
type AssistantRecommendParamsResponse struct {
	ModelName    *string  `json:"model_name"`
	Size         *string  `json:"size"`
	Quality      *string  `json:"quality"`
	OutputFormat *string  `json:"output_format"`
	N            *int     `json:"n"`
	Rationale    string   `json:"rationale"`
	Warnings     []string `json:"warnings"`
	Model        string   `json:"model"`
	DurationMs   int      `json:"duration_ms"`
}

// AssistantJobDiagnoseResponse mirrors AssistantJobDiagnoseResponse.
type AssistantJobDiagnoseResponse struct {
	Summary            string         `json:"summary"`
	LikelyCauses       []string       `json:"likely_causes"`
	RecommendedActions []string       `json:"recommended_actions"`
	Warnings           []string       `json:"warnings"`
	Model              string         `json:"model"`
	DurationMs         int            `json:"duration_ms"`
	SafeJob            map[string]any `json:"safe_job"`
}

// AssistantEditPlanRequest mirrors AssistantEditPlanRequest.
type AssistantEditPlanRequest struct {
	Goal          string  `json:"goal"`
	SourceCount   int     `json:"source_count"`
	HasMask       bool    `json:"has_mask"`
	CurrentPrompt *string `json:"current_prompt"`
	TargetSize    *string `json:"target_size"`
}

// AssistantEditPlanResponse mirrors AssistantEditPlanResponse.
type AssistantEditPlanResponse struct {
	EditPrompt         string   `json:"edit_prompt"`
	SourceRequirements []string `json:"source_requirements"`
	SuggestedSize      *string  `json:"suggested_size"`
	Confidence         float64  `json:"confidence"`
	NextAction         string   `json:"next_action"`
	Warnings           []string `json:"warnings"`
	Model              string   `json:"model"`
	DurationMs         int      `json:"duration_ms"`
}

// AssistantImagePromptResponse mirrors AssistantImagePromptResponse.
type AssistantImagePromptResponse struct {
	Prompt     string   `json:"prompt"`
	Warnings   []string `json:"warnings"`
	Model      string   `json:"model"`
	DurationMs int      `json:"duration_ms"`
}

// AssistantTemporaryImage mirrors AssistantTemporaryImage.
type AssistantTemporaryImage struct {
	B64        string `json:"b64"`
	MimeType   string `json:"mime_type"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Model      string `json:"model"`
	DurationMs int    `json:"duration_ms"`
}

// AssistantImagePromptOptimizeResponse mirrors AssistantImagePromptOptimizeResponse.
type AssistantImagePromptOptimizeResponse struct {
	Prompt            string                  `json:"prompt"`
	ComparisonSummary string                  `json:"comparison_summary"`
	Warnings          []string                `json:"warnings"`
	Model             string                  `json:"model"`
	DurationMs        int                     `json:"duration_ms"`
	TemporaryImage    AssistantTemporaryImage `json:"temporary_image"`
}

// AssistantGalleryMetadataResponse mirrors AssistantGalleryMetadataResponse.
type AssistantGalleryMetadataResponse struct {
	ImageID     string         `json:"image_id"`
	Description string         `json:"description"`
	Prompt      string         `json:"prompt"`
	Analysis    map[string]any `json:"analysis"`
	Model       string         `json:"model"`
	CreatedAt   *string        `json:"created_at"`
	UpdatedAt   *string        `json:"updated_at"`
}

// AssistantGalleryImageResponse mirrors AssistantGalleryImageResponse.
type AssistantGalleryImageResponse struct {
	ImageID     string         `json:"image_id"`
	Description string         `json:"description"`
	Prompt      string         `json:"prompt"`
	Analysis    map[string]any `json:"analysis"`
	Model       string         `json:"model"`
	DurationMs  int            `json:"duration_ms"`
	Persisted   bool           `json:"persisted"`
}

// AssistantGalleryBatchAnalyzeRequest mirrors AssistantGalleryBatchRequest.
type AssistantGalleryBatchAnalyzeRequest struct {
	IDs            []string `json:"ids"`
	SelectionToken *string  `json:"selection_token"`
	TargetLanguage string   `json:"target_language"`
}

// AssistantGalleryBatchJobStatus mirrors AssistantGalleryBatchJobStatus.
type AssistantGalleryBatchJobStatus struct {
	JobID          string  `json:"job_id"`
	Status         string  `json:"status"`
	Stage          *string `json:"stage"`
	Message        *string `json:"message"`
	Progress       int     `json:"progress"`
	RequestedCount int64   `json:"requested_count"`
	ProcessedCount int64   `json:"processed_count"`
	AnalyzedCount  int64   `json:"analyzed_count"`
	MissingCount   int64   `json:"missing_count"`
	FailedCount    int64   `json:"failed_count"`
	CreatedAt      *string `json:"created_at"`
	UpdatedAt      *string `json:"updated_at"`
	Error          *string `json:"error"`
}

func decodeRequiredPrompt(obj map[string]any, errs *validate.ValidationErrors) string {
	v, ok := obj["prompt"]
	if !ok || v == nil {
		errs.Add("Field required", "prompt")
		return ""
	}
	s, ok := validate.AsString(v, []string{"prompt"}, errs)
	if !ok {
		return ""
	}
	validate.CheckStringBounds(s, 1, imagemodels.MaxPromptChars, nil, []string{"prompt"}, errs)
	return s
}

func decodeOptionalStringField(obj map[string]any, key string, minLen, maxLen int, errs *validate.ValidationErrors) *string {
	v, ok := obj[key]
	if !ok || v == nil {
		return nil
	}
	s, ok := validate.AsString(v, []string{key}, errs)
	if !ok {
		return nil
	}
	validate.CheckStringBounds(s, minLen, maxLen, nil, []string{key}, errs)
	return &s
}

func decodeDefaultedStringField(obj map[string]any, key, def string, maxLen int, errs *validate.ValidationErrors) string {
	v, ok := obj[key]
	if !ok || v == nil {
		return def
	}
	s, ok := validate.AsString(v, []string{key}, errs)
	if !ok {
		return def
	}
	validate.CheckStringBounds(s, 0, maxLen, nil, []string{key}, errs)
	return s
}

func decodeLiteralField(obj map[string]any, key, def string, allowed []string, errs *validate.ValidationErrors) string {
	v, ok := obj[key]
	if !ok || v == nil {
		return def
	}
	s, ok := validate.AsString(v, []string{key}, errs)
	if !ok {
		return def
	}
	validate.CheckLiteral(s, allowed, []string{key}, errs)
	return s
}

func decodeOptionalLiteralField(obj map[string]any, key string, allowed []string, errs *validate.ValidationErrors) *string {
	v, ok := obj[key]
	if !ok || v == nil {
		return nil
	}
	s, ok := validate.AsString(v, []string{key}, errs)
	if !ok {
		return nil
	}
	validate.CheckLiteral(s, allowed, []string{key}, errs)
	return &s
}

func decodeOptionalSizeField(obj map[string]any, key string, errs *validate.ValidationErrors) *string {
	v, ok := obj[key]
	if !ok || v == nil {
		return nil
	}
	s, ok := validate.AsString(v, []string{key}, errs)
	if !ok {
		return nil
	}
	norm, err := generation.ValidateImageSize(s, false)
	if err != nil {
		errs.Add(err.Error(), key)
		return nil
	}
	return &norm
}

func decodeGenerationHintFields(
	obj map[string]any,
	apiPathKey, modelKey, sizeKey, qualityKey, outputFmtKey string,
	errs *validate.ValidationErrors,
) (apiPath, model, size, quality, outputFmt *string) {
	apiPath = decodeOptionalLiteralField(obj, apiPathKey, generation.AllowedAPIPaths, errs)
	model = decodeOptionalStringField(obj, modelKey, 0, 200, errs)
	size = decodeOptionalSizeField(obj, sizeKey, errs)
	quality = decodeOptionalLiteralField(obj, qualityKey, generation.AllowedQualities, errs)
	outputFmt = decodeOptionalLiteralField(obj, outputFmtKey, generation.AllowedOutputFormats, errs)
	return
}

// DecodeAssistantPromptRewriteRequest strictly decodes POST /api/assistant/prompt/rewrite.
func DecodeAssistantPromptRewriteRequest(raw []byte) (AssistantPromptRewriteRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AssistantPromptRewriteRequest{}, errs
	}
	var req AssistantPromptRewriteRequest
	req.Prompt = decodeRequiredPrompt(obj, errs)
	req.Instruction = decodeDefaultedStringField(obj, "instruction", "", 2000, errs)
	req.TargetLanguage = decodeLiteralField(obj, "target_language", "en", allowedTargetLanguages, errs)
	req.APIPath, req.Model, req.Size, req.Quality, req.OutputFormat = decodeGenerationHintFields(
		obj, "api_path", "model", "size", "quality", "output_format", errs,
	)
	validate.CheckAllowedFields(obj, map[string]struct{}{
		"prompt": {}, "instruction": {}, "target_language": {},
		"api_path": {}, "model": {}, "size": {}, "quality": {}, "output_format": {},
	}, nil, errs)
	if errs.HasErrors() {
		return AssistantPromptRewriteRequest{}, errs
	}
	return req, nil
}

// DecodeAssistantPromptCheckRequest strictly decodes POST /api/assistant/prompt/check.
func DecodeAssistantPromptCheckRequest(raw []byte) (AssistantPromptCheckRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AssistantPromptCheckRequest{}, errs
	}
	var req AssistantPromptCheckRequest
	req.Prompt = decodeRequiredPrompt(obj, errs)
	req.APIPath, req.Model, req.Size, req.Quality, req.OutputFormat = decodeGenerationHintFields(
		obj, "api_path", "model", "size", "quality", "output_format", errs,
	)
	validate.CheckAllowedFields(obj, map[string]struct{}{
		"prompt": {}, "api_path": {}, "model": {}, "size": {}, "quality": {}, "output_format": {},
	}, nil, errs)
	if errs.HasErrors() {
		return AssistantPromptCheckRequest{}, errs
	}
	return req, nil
}

// DecodeAssistantPromptVariantsRequest strictly decodes POST /api/assistant/prompt/variants.
func DecodeAssistantPromptVariantsRequest(raw []byte) (AssistantPromptVariantsRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AssistantPromptVariantsRequest{}, errs
	}
	var req AssistantPromptVariantsRequest
	req.Prompt = decodeRequiredPrompt(obj, errs)
	req.Instruction = decodeDefaultedStringField(obj, "instruction", "", 2000, errs)
	req.Count = 3
	if v, ok := obj["count"]; ok && v != nil {
		if n, ok := validate.AsIntLax(v, []string{"count"}, errs); ok {
			if validate.CheckIntBounds(n, 1, 6, true, true, []string{"count"}, errs) {
				req.Count = int(n)
			}
		}
	}
	req.TargetLanguage = decodeLiteralField(obj, "target_language", "en", allowedTargetLanguages, errs)
	req.APIPath, req.Model, req.Size, req.Quality, req.OutputFormat = decodeGenerationHintFields(
		obj, "api_path", "model", "size", "quality", "output_format", errs,
	)
	validate.CheckAllowedFields(obj, map[string]struct{}{
		"prompt": {}, "instruction": {}, "count": {}, "target_language": {},
		"api_path": {}, "model": {}, "size": {}, "quality": {}, "output_format": {},
	}, nil, errs)
	if errs.HasErrors() {
		return AssistantPromptVariantsRequest{}, errs
	}
	return req, nil
}

// DecodeAssistantRecommendParamsRequest strictly decodes POST /api/assistant/generate/recommend-params.
func DecodeAssistantRecommendParamsRequest(raw []byte) (AssistantRecommendParamsRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AssistantRecommendParamsRequest{}, errs
	}
	var req AssistantRecommendParamsRequest
	req.Prompt = decodeRequiredPrompt(obj, errs)
	req.APIPath, req.CurrentModel, req.CurrentSize, req.CurrentQuality, req.CurrentOutputFormat = decodeGenerationHintFields(
		obj, "api_path", "current_model", "current_size", "current_quality", "current_output_format", errs,
	)
	if v, ok := obj["current_n"]; ok && v != nil {
		if n, ok := validate.AsIntLax(v, []string{"current_n"}, errs); ok {
			if validate.CheckIntBounds(n, 1, 10, true, true, []string{"current_n"}, errs) {
				ni := int(n)
				req.CurrentN = &ni
			}
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{
		"prompt": {}, "api_path": {}, "current_model": {}, "current_size": {},
		"current_quality": {}, "current_output_format": {}, "current_n": {},
	}, nil, errs)
	if errs.HasErrors() {
		return AssistantRecommendParamsRequest{}, errs
	}
	return req, nil
}

// DecodeAssistantEditPlanRequest strictly decodes POST /api/assistant/edit/plan.
func DecodeAssistantEditPlanRequest(raw []byte) (AssistantEditPlanRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AssistantEditPlanRequest{}, errs
	}
	var req AssistantEditPlanRequest
	if v, ok := obj["goal"]; !ok || v == nil {
		errs.Add("Field required", "goal")
	} else if s, ok := validate.AsString(v, []string{"goal"}, errs); ok {
		normalized := strings.TrimSpace(s)
		if normalized == "" {
			errs.Add("Value error, goal must not be empty", "goal")
		} else if validate.CheckStringBounds(s, 1, 2000, nil, []string{"goal"}, errs) {
			req.Goal = normalized
		}
	}
	if v, ok := obj["source_count"]; ok && v != nil {
		if n, ok := validate.AsIntLax(v, []string{"source_count"}, errs); ok {
			if validate.CheckIntBounds(n, 0, 16, true, true, []string{"source_count"}, errs) {
				req.SourceCount = int(n)
			}
		}
	}
	if v, ok := obj["has_mask"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"has_mask"}, errs); ok {
			req.HasMask = b
		}
	}
	req.CurrentPrompt = decodeOptionalStringField(obj, "current_prompt", 0, imagemodels.MaxPromptChars, errs)
	req.TargetSize = decodeOptionalStringField(obj, "target_size", 0, 40, errs)
	validate.CheckAllowedFields(obj, map[string]struct{}{
		"goal": {}, "source_count": {}, "has_mask": {}, "current_prompt": {}, "target_size": {},
	}, nil, errs)
	if errs.HasErrors() {
		return AssistantEditPlanRequest{}, errs
	}
	return req, nil
}

// DecodeAssistantGalleryBatchAnalyzeRequest strictly decodes POST /api/assistant/gallery/batch/analyze.
func DecodeAssistantGalleryBatchAnalyzeRequest(raw []byte) (AssistantGalleryBatchAnalyzeRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AssistantGalleryBatchAnalyzeRequest{}, errs
	}
	var req AssistantGalleryBatchAnalyzeRequest
	if v, ok := obj["ids"]; ok && v != nil {
		arr, ok := v.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "ids")
		} else if len(arr) > 1000 {
			errs.Add("List should have at most 1000 items after validation, not more", "ids")
		} else {
			seen := make(map[string]struct{}, len(arr))
			ids := make([]string, 0, len(arr))
			for idx, elem := range arr {
				loc := []string{"ids", strconv.Itoa(idx)}
				s, ok := validate.AsString(elem, loc, errs)
				if !ok {
					continue
				}
				if !validate.CheckStringBounds(s, 1, 128, nil, loc, errs) {
					continue
				}
				if _, dup := seen[s]; !dup {
					seen[s] = struct{}{}
					ids = append(ids, s)
				}
			}
			req.IDs = ids
		}
	}
	if v, ok := obj["selection_token"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"selection_token"}, errs); ok {
			if validate.CheckStringBounds(s, 1, 128, nil, []string{"selection_token"}, errs) {
				req.SelectionToken = &s
			}
		}
	}
	if !errs.HasErrors() {
		hasIDs := len(req.IDs) > 0
		hasTok := req.SelectionToken != nil && strings.TrimSpace(*req.SelectionToken) != ""
		if hasIDs == hasTok {
			errs.Add("Provide exactly one of ids or selection_token")
		}
	}
	req.TargetLanguage = decodeLiteralField(obj, "target_language", "en", allowedBinaryTargetLanguages, errs)
	validate.CheckAllowedFields(obj, map[string]struct{}{
		"ids": {}, "selection_token": {}, "target_language": {},
	}, nil, errs)
	if errs.HasErrors() {
		return AssistantGalleryBatchAnalyzeRequest{}, errs
	}
	return req, nil
}
