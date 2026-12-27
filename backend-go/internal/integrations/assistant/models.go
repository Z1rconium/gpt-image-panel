package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

const (
	// ModelsMaxResponseBytes caps the decompressed model list payload.
	ModelsMaxResponseBytes = 2 * 1024 * 1024
	// ModelsTimeoutSeconds is the hard ceiling for one model list query.
	ModelsTimeoutSeconds = 10
	// ModelsMaxIDLength matches the saved-model field limit.
	ModelsMaxIDLength = 200
)

// Stable error codes for a model list query. The values are part of the API
// contract: the frontend maps them to localized copy.
const (
	ModelsCodeNotConfigured    = "assistant_models_not_configured"
	ModelsCodeDisabled         = "assistant_models_disabled"
	ModelsCodeKeyRequired      = "assistant_models_key_required"
	ModelsCodeInvalidTarget    = "assistant_models_invalid_target"
	ModelsCodeUnauthorized     = "assistant_models_unauthorized"
	ModelsCodeUnsupported      = "assistant_models_unsupported"
	ModelsCodeRateLimited      = "assistant_models_rate_limited"
	ModelsCodeUpstreamError    = "assistant_models_upstream_error"
	ModelsCodeTimeout          = "assistant_models_timeout"
	ModelsCodeInvalidResponse  = "assistant_models_invalid_response"
	ModelsCodeResponseTooLarge = "assistant_models_response_too_large"
)

// ModelsError classifies a model list failure with its HTTP status and a stable code.
type ModelsError struct {
	Status  int
	Code    string
	Message string
	Err     error
}

// Error implements error.
func (e *ModelsError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	return e.Message
}

// Unwrap returns the wrapped error if any.
func (e *ModelsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func newModelsError(status int, code, message string, err error) *ModelsError {
	return &ModelsError{Status: status, Code: code, Message: message, Err: err}
}

// ModelsRequestParams configures one model list query.
type ModelsRequestParams struct {
	APIURL         string
	APIKey         string
	TimeoutSeconds int
}

// NormalizeModelsBase returns the validated relay base a model list query targets.
func NormalizeModelsBase(apiURL string) (string, error) {
	base := apipaths.AssistantModelsBaseURL(apiURL)
	if strings.TrimSpace(base) == "" {
		return "", errors.New("AI Assistant endpoint URL is not configured")
	}
	return validators.NormalizeUpstreamBaseURL(base)
}

// BuildAssistantModelsURL resolves a configured assistant URL onto its /v1/models endpoint.
//
// It intentionally bypasses NormalizeAPIPath: the assistant chat path normalizer
// rewrites every input onto /v1/chat/completions or /v1/responses, which would
// replace the model list path with a chat path.
func BuildAssistantModelsURL(apiURL string) (string, error) {
	base, err := NormalizeModelsBase(apiURL)
	if err != nil {
		return "", err
	}
	return apipaths.BuildUpstreamURL(base, apipaths.ModelsAPIPath), nil
}

// ValidateModelsEndpointWithPool normalizes and SSRF-validates the model list endpoint via pool.
func ValidateModelsEndpointWithPool(ctx context.Context, pool *httpx.ClientPool, apiURL string) (string, error) {
	endpoint, err := BuildAssistantModelsURL(apiURL)
	if err != nil {
		return "", err
	}
	return pool.PrepareUpstreamURL(ctx, endpoint, false)
}

// modelsTimeoutSeconds caps the query at ModelsTimeoutSeconds while honoring a shorter configured timeout.
func modelsTimeoutSeconds(params ModelsRequestParams, cfg *config.Config) int {
	timeout := params.TimeoutSeconds
	if timeout <= 0 {
		timeout = 60
		if cfg != nil && cfg.PromptOptimizerTimeoutSeconds > 0 {
			timeout = cfg.PromptOptimizerTimeoutSeconds
		}
	}
	if timeout > ModelsTimeoutSeconds {
		timeout = ModelsTimeoutSeconds
	}
	return timeout
}

// isControlCharacter reports whether r must not appear in a model id.
func isControlCharacter(r rune) bool {
	return r < 0x20 || r == 0x7f
}

// ExtractModelIDs parses an OpenAI-compatible model list payload into stable ids.
//
// Ids are trimmed, deduplicated exactly (case-sensitive), and sorted so callers
// and tests always see the same order. Ids containing control characters or
// exceeding ModelsMaxIDLength are dropped instead of failing the whole list.
func ExtractModelIDs(raw []byte) ([]string, error) {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, newModelsError(http.StatusBadGateway, ModelsCodeInvalidResponse,
			"AI Assistant model list response was not valid JSON", err)
	}
	trimmedData := strings.TrimSpace(string(envelope.Data))
	if trimmedData == "" || trimmedData == "null" {
		return nil, newModelsError(http.StatusBadGateway, ModelsCodeInvalidResponse,
			"AI Assistant model list response did not include a data list", nil)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(envelope.Data, &items); err != nil {
		return nil, newModelsError(http.StatusBadGateway, ModelsCodeInvalidResponse,
			"AI Assistant model list response did not include a data list", err)
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		var entry struct {
			ID any `json:"id"`
		}
		if err := json.Unmarshal(item, &entry); err != nil {
			continue
		}
		id, ok := entry.ID.(string)
		if !ok {
			continue
		}
		id = strings.TrimSpace(id)
		if id == "" || len([]rune(id)) > ModelsMaxIDLength {
			continue
		}
		if strings.ContainsFunc(id, isControlCharacter) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// ListModels fetches the model ids advertised by the configured assistant endpoint.
//
// Every failure is mapped onto *ModelsError so the route can answer with a
// stable code. Messages never carry the API key, the authorization header, the
// request body, or the raw upstream payload.
func (c *Client) ListModels(ctx context.Context, params ModelsRequestParams) ([]string, error) {
	if c == nil || c.pool == nil {
		return nil, errors.New("assistant HTTP client pool is not configured")
	}
	var cfg *config.Config
	if c.cfgStore != nil {
		cfg = c.cfgStore.Load()
	}
	timeoutSeconds := modelsTimeoutSeconds(params, cfg)

	// Validate the final target before any credential is attached.
	endpoint, err := ValidateModelsEndpointWithPool(ctx, c.pool, params.APIURL)
	if err != nil {
		return nil, newModelsError(http.StatusBadRequest, ModelsCodeInvalidTarget,
			"AI Assistant endpoint URL is not allowed: "+redaction.RedactSensitiveText(err.Error(), params.APIKey), err)
	}

	httpClient, err := c.pool.Get(httpx.TimeoutUpstream, "", true)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, newModelsError(http.StatusBadRequest, ModelsCodeInvalidTarget,
			"AI Assistant endpoint URL is not allowed", err)
	}
	req.Header.Set("Accept", "application/json")
	if params.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+params.APIKey)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(err) {
			return nil, newModelsError(http.StatusGatewayTimeout, ModelsCodeTimeout,
				"AI Assistant model list request timed out", err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, newModelsError(http.StatusBadGateway, ModelsCodeUpstreamError,
			"AI Assistant model list connection error: "+redaction.RedactSensitiveText(err.Error(), params.APIKey), err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, ModelsMaxResponseBytes+1))
	if rerr != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(rerr) {
			return nil, newModelsError(http.StatusGatewayTimeout, ModelsCodeTimeout,
				"AI Assistant model list request timed out", rerr)
		}
		return nil, newModelsError(http.StatusBadGateway, ModelsCodeUpstreamError,
			"AI Assistant model list connection error: "+redaction.RedactSensitiveText(rerr.Error(), params.APIKey), rerr)
	}
	if int64(len(raw)) > ModelsMaxResponseBytes {
		return nil, newModelsError(http.StatusBadGateway, ModelsCodeResponseTooLarge,
			fmt.Sprintf("AI Assistant model list response exceeded %d bytes", ModelsMaxResponseBytes), nil)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, modelsStatusError(resp.StatusCode, params.APIKey)
	}
	return ExtractModelIDs(raw)
}

// modelsStatusError maps an upstream status onto the model list error contract.
// Upstream 401/403 must never surface as 401: the panel client treats 401 as an
// expired panel session.
func modelsStatusError(statusCode int, apiKey string) *ModelsError {
	label := "AI Assistant model list request returned HTTP " + strconv.Itoa(statusCode)
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return newModelsError(http.StatusBadGateway, ModelsCodeUnauthorized,
			"AI Assistant endpoint rejected the API key for its model list", nil)
	case statusCode == http.StatusTooManyRequests:
		return newModelsError(http.StatusBadGateway, ModelsCodeRateLimited,
			"AI Assistant endpoint rate limited its model list", nil)
	case statusCode == http.StatusNotFound || statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusNotImplemented:
		return newModelsError(http.StatusBadGateway, ModelsCodeUnsupported,
			"AI Assistant endpoint does not support listing models", nil)
	default:
		return newModelsError(http.StatusBadGateway, ModelsCodeUpstreamError,
			redaction.RedactSensitiveText(label, apiKey), nil)
	}
}
