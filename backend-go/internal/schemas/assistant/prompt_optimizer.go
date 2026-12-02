package assistant

import (
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const (
	MaxSystemPromptChars   = 20000
	MaxIntentChars         = 1200
	MaxOptimizerModelChars = 200
	MaxOptimizerSizeChars  = 40
)

var (
	AllowedTargetLanguages = []string{"en", "zh-CN", "same"}

	systemPromptAllowedFields = map[string]struct{}{
		"system_prompt": {},
	}
	optimizeAllowedFields = map[string]struct{}{
		"prompt":          {},
		"intent":          {},
		"target_language": {},
		"api_path":        {},
		"model":           {},
		"size":            {},
		"quality":         {},
	}
)

// PromptOptimizerSystemPromptResponse mirrors PromptOptimizerSystemPromptResponse.
type PromptOptimizerSystemPromptResponse struct {
	SystemPrompt        string `json:"system_prompt"`
	DefaultSystemPrompt string `json:"default_system_prompt"`
	Customized          bool   `json:"customized"`
}

// PromptOptimizerSystemPromptRequest mirrors PromptOptimizerSystemPromptRequest.
type PromptOptimizerSystemPromptRequest struct {
	SystemPrompt string `json:"system_prompt"`
}

// PromptOptimizeRequest mirrors PromptOptimizeRequest.
type PromptOptimizeRequest struct {
	Prompt         string  `json:"prompt"`
	Intent         *string `json:"intent"`
	TargetLanguage string  `json:"target_language"`
	APIPath        *string `json:"api_path"`
	Model          *string `json:"model"`
	Size           *string `json:"size"`
	Quality        *string `json:"quality"`
}

// PromptOptimizeResponse mirrors PromptOptimizeResponse.
type PromptOptimizeResponse struct {
	OptimizedPrompt string `json:"optimized_prompt"`
	Model           string `json:"model"`
	DurationMs      int    `json:"duration_ms"`
}

// PromptOptimizerHealthResponse mirrors PromptOptimizerHealthResponse.
type PromptOptimizerHealthResponse struct {
	Status     string `json:"status"`
	Message    string `json:"message"`
	Model      string `json:"model"`
	DurationMs int    `json:"duration_ms"`
	StatusCode *int   `json:"status_code"`
}

// CredentialProbeRequest mirrors backend/app/schemas/presets.py:CredentialProbeRequest.
type CredentialProbeRequest struct {
	UseCredentials bool `json:"use_credentials"`
}

// DecodePromptOptimizerSystemPromptRequest parses and strictly validates PromptOptimizerSystemPromptRequest.
func DecodePromptOptimizerSystemPromptRequest(raw []byte) (*PromptOptimizerSystemPromptRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	req := &PromptOptimizerSystemPromptRequest{}
	v, ok := obj["system_prompt"]
	if !ok {
		errs.Add("Field required", "system_prompt")
	} else if v == nil {
		errs.Add("Input should be a valid string", "system_prompt")
	} else if s, ok := validate.AsString(v, []string{"system_prompt"}, errs); ok {
		if validate.CheckStringBounds(s, 1, MaxSystemPromptChars, nil, []string{"system_prompt"}, errs) {
			if strings.TrimSpace(s) == "" {
				errs.Add("Value error, system_prompt must not be empty", "system_prompt")
			} else {
				req.SystemPrompt = s
			}
		}
	}
	validate.CheckAllowedFields(obj, systemPromptAllowedFields, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// DecodePromptOptimizeRequest parses and strictly validates PromptOptimizeRequest.
func DecodePromptOptimizeRequest(raw []byte) (*PromptOptimizeRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	req := &PromptOptimizeRequest{
		TargetLanguage: "en",
	}

	if v, ok := obj["prompt"]; !ok {
		errs.Add("Field required", "prompt")
	} else if v == nil {
		errs.Add("Input should be a valid string", "prompt")
	} else if s, ok := validate.AsString(v, []string{"prompt"}, errs); ok {
		if validate.CheckStringBounds(s, 1, imagemodels.MaxPromptChars, nil, []string{"prompt"}, errs) {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				errs.Add("Value error, prompt must not be empty", "prompt")
			} else {
				req.Prompt = trimmed
			}
		}
	}

	if v, ok := obj["intent"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"intent"}, errs); ok {
			if validate.CheckStringBounds(s, 0, MaxIntentChars, nil, []string{"intent"}, errs) {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					req.Intent = &trimmed
				}
			}
		}
	}

	if v, ok := obj["target_language"]; ok {
		if v == nil {
			errs.Add("Input should be 'en', 'zh-CN' or 'same'", "target_language")
		} else if s, ok := validate.AsString(v, []string{"target_language"}, errs); ok {
			if validate.CheckLiteral(s, AllowedTargetLanguages, []string{"target_language"}, errs) {
				req.TargetLanguage = s
			}
		}
	}

	if v, ok := obj["api_path"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"api_path"}, errs); ok {
			if validate.CheckLiteral(s, generation.AllowedAPIPaths, []string{"api_path"}, errs) {
				norm := apipaths.NormalizeAPIPath(s, nil)
				req.APIPath = &norm
			}
		}
	}

	if v, ok := obj["model"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"model"}, errs); ok {
			if validate.CheckStringBounds(s, 0, MaxOptimizerModelChars, nil, []string{"model"}, errs) {
				req.Model = &s
			}
		}
	}

	if v, ok := obj["size"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"size"}, errs); ok {
			if validate.CheckStringBounds(s, 0, MaxOptimizerSizeChars, nil, []string{"size"}, errs) {
				req.Size = &s
			}
		}
	}

	if v, ok := obj["quality"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"quality"}, errs); ok {
			if validate.CheckLiteral(s, generation.AllowedQualities, []string{"quality"}, errs) {
				req.Quality = &s
			}
		}
	}

	validate.CheckAllowedFields(obj, optimizeAllowedFields, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// DecodeCredentialProbeRequest decodes optional JSON body for CredentialProbeRequest (empty body uses defaults).
func DecodeCredentialProbeRequest(raw []byte) (*CredentialProbeRequest, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	if len(obj) == 0 {
		return &CredentialProbeRequest{}, nil
	}
	errs := &validate.ValidationErrors{}
	req := &CredentialProbeRequest{}
	if v, ok := obj["use_credentials"]; ok {
		if v == nil {
			errs.Add("Input should be a valid boolean", "use_credentials")
		} else if b, ok := validate.AsBoolLax(v, []string{"use_credentials"}, errs); ok {
			req.UseCredentials = b
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"use_credentials": {}}, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	if !req.UseCredentials {
		return req, nil
	}
	return req, nil
}

// FormatStatusError formats HTTP error code nicely if needed.
func (r PromptOptimizerHealthResponse) WithStatus(code int) PromptOptimizerHealthResponse {
	r.StatusCode = &code
	return r
}

var _ = fmt.Sprintf
