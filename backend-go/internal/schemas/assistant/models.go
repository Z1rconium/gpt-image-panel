package assistant

import (
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const (
	// AssistantModelsURLMaxLength matches the saved endpoint URL limit.
	AssistantModelsURLMaxLength = 2048
	// AssistantModelsAPIKeyMaxLength matches the saved credential limit.
	AssistantModelsAPIKeyMaxLength = 8192
)

// AssistantModelsRequest carries the connection a model list query may use.
//
// Nil fields mean "use the saved connection": an absent or JSON null api_url /
// api_key falls back to the stored Prompt Optimizer connection, while an
// explicit empty string means the user cleared the value and must not silently
// reuse it. The stored credential is only reused when the requested relay base
// matches the saved one.
type AssistantModelsRequest struct {
	APIURL *string `json:"api_url"`
	APIKey *string `json:"api_key"`
}

// AssistantModelsResponse lists the model ids the configured endpoint advertises.
type AssistantModelsResponse struct {
	Models []string `json:"models"`
}

var assistantModelsFields = map[string]struct{}{
	"api_url": {},
	"api_key": {},
}

// DecodeAssistantModelsRequest strictly validates POST /api/assistant/models.
func DecodeAssistantModelsRequest(raw []byte, cfg *config.Config) (AssistantModelsRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AssistantModelsRequest{}, errs
	}
	validate.CheckAllowedFields(obj, assistantModelsFields, nil, errs)

	req := AssistantModelsRequest{}

	if v, exists := obj["api_url"]; exists && v != nil {
		if s, ok := validate.AsString(v, []string{"api_url"}, errs); ok {
			if validate.CheckStringBounds(s, 0, AssistantModelsURLMaxLength, nil, []string{"api_url"}, errs) {
				trimmed := strings.TrimSpace(s)
				if trimmed == "" {
					empty := ""
					req.APIURL = &empty
				} else if norm, uerr := validators.NormalizeUpstreamBaseURL(trimmed); uerr != nil {
					errs.Add(uerr.Error(), "api_url")
				} else {
					req.APIURL = &norm
				}
			}
		}
	}

	if v, exists := obj["api_key"]; exists && v != nil {
		if s, ok := validate.AsString(v, []string{"api_key"}, errs); ok {
			if validate.CheckStringBounds(s, 0, AssistantModelsAPIKeyMaxLength, nil, []string{"api_key"}, errs) {
				trimmed := strings.TrimSpace(s)
				switch {
				case trimmed == "":
					// Explicitly cleared: never fall back to the stored credential.
					empty := ""
					req.APIKey = &empty
				case trimmed == settings.MaskedSecretValue:
					// The mask means "keep the stored credential".
					req.APIKey = nil
				default:
					reg, rerr := secrets.NewRegistry(cfg, nil)
					if rerr != nil {
						errs.Add(rerr.Error(), "api_key")
					} else if norm, nerr := reg.NormalizeSecretEnvRefOrPlaintext(trimmed, "Prompt optimizer API key", nil); nerr != nil {
						errs.Add(nerr.Error(), "api_key")
					} else {
						req.APIKey = &norm
					}
				}
			}
		}
	}

	if errs.HasErrors() {
		return AssistantModelsRequest{}, errs
	}
	return req, nil
}
