package apipaths

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

const (
	DefaultAPIPath         = "/v1/images/generations"
	ResponsesAPIPath       = "/v1/responses"
	ChatCompletionsAPIPath = "/v1/chat/completions"
	// ModelsAPIPath is the OpenAI-compatible model list path appended to a relay base.
	ModelsAPIPath         = "/v1/models"
	DefaultImageModel     = "gpt-image-2"
	DefaultResponseFormat = "url"
	ProviderKindOpenAI    = "openai"
	ProviderKindAsyncJSON = "async_json"
)

var versionedBasePathRe = regexp.MustCompile(`/v\d+(?:alpha|beta)?(?:/openai)?$`)

// NormalizeAPIPath normalizes preset api_path to one of the 3 allowed OpenAI paths.
func NormalizeAPIPath(apiPath string, cfg *config.Config) string {
	val := strings.TrimSpace(apiPath)
	if val == "" && cfg != nil {
		val = strings.TrimSpace(cfg.DefaultAPIPath)
	}
	switch val {
	case DefaultAPIPath, ResponsesAPIPath, ChatCompletionsAPIPath:
		return val
	default:
		return DefaultAPIPath
	}
}

// NormalizeAssistantAPIPath normalizes assistant api_path to chat completions or responses.
func NormalizeAssistantAPIPath(value, def string) string {
	if def == "" {
		def = ChatCompletionsAPIPath
	}
	norm := strings.TrimSpace(value)
	if norm == ChatCompletionsAPIPath || norm == ResponsesAPIPath {
		return norm
	}
	return def
}

// DefaultModelForAPIPath returns the default image model for apiPath.
func DefaultModelForAPIPath(apiPath string, cfg *config.Config) string {
	if NormalizeAPIPath(apiPath, cfg) == ResponsesAPIPath && cfg != nil {
		if rm := strings.TrimSpace(cfg.DefaultResponsesModel); rm != "" {
			return rm
		}
	}
	return DefaultImageModel
}

// NormalizeDefaultModel returns trimmed defaultModel or the fallback for apiPath.
func NormalizeDefaultModel(defaultModel, apiPath string, cfg *config.Config) string {
	if v := strings.TrimSpace(defaultModel); v != "" {
		return v
	}
	return DefaultModelForAPIPath(apiPath, cfg)
}

// NormalizeDefaultResponseFormat normalizes response_format to "", "url", or "b64_json".
func NormalizeDefaultResponseFormat(responseFormat *string) string {
	if responseFormat == nil {
		return DefaultResponseFormat
	}
	v := strings.TrimSpace(*responseFormat)
	switch v {
	case "", "url", "b64_json":
		return v
	default:
		return DefaultResponseFormat
	}
}

// BuildUpstreamURL resolves an upstream endpoint from a base or endpoint URL and canonical API path.
func BuildUpstreamURL(apiURL, apiPath string) string {
	baseURL := strings.TrimRight(apiURL, "/")
	path := "/" + strings.TrimLeft(apiPath, "/")
	if strings.HasSuffix(baseURL, path) {
		return baseURL
	}
	if strings.HasPrefix(path, "/v1/") {
		unversionedPath := path[3:]
		if strings.HasSuffix(baseURL, unversionedPath) {
			return baseURL
		}
		if parsed, err := url.Parse(baseURL); err == nil {
			parsedPath := strings.TrimRight(parsed.Path, "/")
			if versionedBasePathRe.MatchString(parsedPath) {
				return baseURL + unversionedPath
			}
		}
	}
	return baseURL + path
}

// assistantModelsSuffixes lists the endpoint suffixes a configured assistant URL
// may end with. The model list is served from the relay base, so the full
// versioned and unversioned chat/responses suffixes are stripped before
// ModelsAPIPath is appended.
var assistantModelsSuffixes = []string{
	ChatCompletionsAPIPath,
	ResponsesAPIPath,
	"/chat/completions",
	"/responses",
}

// AssistantModelsBaseURL returns the relay base a model list query targets for a
// configured assistant URL. It is pure string normalization; callers validate
// the result with validators.NormalizeUpstreamBaseURL.
func AssistantModelsBaseURL(apiURL string) string {
	base := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	for _, suffix := range assistantModelsSuffixes {
		if strings.HasSuffix(base, suffix) {
			return strings.TrimRight(base[:len(base)-len(suffix)], "/")
		}
	}
	return base
}

// BuildOptimizerEndpointURL normalizes a Prompt Optimizer base or endpoint URL onto chat completions.
func BuildOptimizerEndpointURL(apiURL string) string {
	baseURL := strings.TrimRight(apiURL, "/")
	for _, pair := range [][2]string{
		{ResponsesAPIPath, ChatCompletionsAPIPath},
		{"/responses", "/chat/completions"},
	} {
		if strings.HasSuffix(baseURL, pair[0]) {
			return baseURL[:len(baseURL)-len(pair[0])] + pair[1]
		}
	}
	return BuildUpstreamURL(baseURL, ChatCompletionsAPIPath)
}

// NormalizeProviderKind normalizes provider_kind to "openai" or "async_json".
func NormalizeProviderKind(value any) string {
	if s, ok := value.(string); ok {
		trimmed := strings.TrimSpace(s)
		if trimmed == ProviderKindOpenAI || trimmed == ProviderKindAsyncJSON {
			return trimmed
		}
	}
	return ProviderKindOpenAI
}

// NormalizeProviderConfig extracts a non-empty provider_config map from a JSON string or map.
func NormalizeProviderConfig(value any) map[string]any {
	if value == nil {
		return nil
	}
	if s, ok := value.(string); ok {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return nil
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || len(parsed) == 0 {
			return nil
		}
		return parsed
	}
	if m, ok := value.(map[string]any); ok && len(m) > 0 {
		return m
	}
	return nil
}
