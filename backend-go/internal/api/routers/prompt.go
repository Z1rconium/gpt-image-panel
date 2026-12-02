package routers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/promptoptimizer"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

// PromptHandler serves the 4 P4 prompt optimizer HTTP routes.
type PromptHandler struct {
	cfgStore *config.Store
	settings *settingsstore.Store
	client   *promptoptimizer.Client
}

// NewPromptHandler constructs a PromptHandler.
func NewPromptHandler(cfgStore *config.Store, settings *settingsstore.Store, client *promptoptimizer.Client) *PromptHandler {
	return &PromptHandler{cfgStore: cfgStore, settings: settings, client: client}
}

func (h *PromptHandler) systemPromptResponse(sysPrompt string) assistant.PromptOptimizerSystemPromptResponse {
	return assistant.PromptOptimizerSystemPromptResponse{
		SystemPrompt:        sysPrompt,
		DefaultSystemPrompt: promptoptimizer.DefaultSystemPrompt,
		Customized:          h.client.HasCustomSystemPrompt(),
	}
}

type promptRuntimeError struct {
	status int
	detail string
}

func (e *promptRuntimeError) Error() string { return e.detail }

func (h *PromptHandler) resolveOptimizerRuntime(
	ctx context.Context,
	includeCredentials bool,
) (apiURL, model string, timeoutSec int, apiKey string, err error) {
	st, err := h.settings.LoadSettings(ctx)
	if err != nil {
		return "", "", 0, "", err
	}
	if !st.AIAssistant.Enabled {
		return "", "", 0, "", &promptRuntimeError{status: http.StatusBadRequest, detail: "Prompt optimizer is not enabled"}
	}
	rawURL := strings.TrimSpace(st.PromptOptimizer.APIURL)
	if rawURL == "" {
		return "", "", 0, "", &promptRuntimeError{status: http.StatusBadRequest, detail: "Prompt optimizer endpoint URL is not configured"}
	}
	cfg := h.cfgStore.Load()
	var key string
	if includeCredentials {
		resolved, rerr := promptoptimizer.ResolveAPIKey(cfg, st.PromptOptimizer.APIKey, rawURL)
		if rerr != nil {
			return "", "", 0, "", &promptRuntimeError{status: http.StatusBadRequest, detail: rerr.Error()}
		}
		key = resolved
		if strings.TrimSpace(key) == "" {
			return "", "", 0, "", &promptRuntimeError{status: http.StatusBadRequest, detail: "Prompt optimizer API key is not configured"}
		}
	}
	validated, verr := promptoptimizer.ValidateEndpoint(ctx, rawURL)
	if verr != nil {
		return "", "", 0, "", &promptRuntimeError{status: http.StatusBadRequest, detail: verr.Error()}
	}
	if validated == "" {
		validated = rawURL
	}
	modelName := strings.TrimSpace(st.PromptOptimizer.Model)
	tSec := st.PromptOptimizer.TimeoutSeconds
	if tSec <= 0 {
		tSec = 60
	}
	return validated, modelName, tSec, key, nil
}

// GetSystemPrompt handles GET /api/prompt/optimizer-system-prompt.
func (h *PromptHandler) GetSystemPrompt(w http.ResponseWriter, r *http.Request) {
	sp := h.client.LoadSystemPrompt()
	middleware.WriteJSON(w, http.StatusOK, h.systemPromptResponse(sp))
}

// UpdateSystemPrompt handles POST /api/prompt/optimizer-system-prompt.
func (h *PromptHandler) UpdateSystemPrompt(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := assistant.DecodePromptOptimizerSystemPromptRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	saved, err := h.client.SaveSystemPrompt(req.SystemPrompt)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", err.Error(), nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, h.systemPromptResponse(saved))
}

// Optimize handles POST /api/prompt/optimize.
func (h *PromptHandler) Optimize(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := assistant.DecodePromptOptimizeRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	apiURL, model, timeoutSec, apiKey, err := h.resolveOptimizerRuntime(r.Context(), true)
	if err != nil {
		var rErr *promptRuntimeError
		if errors.As(err, &rErr) {
			writeRouteError(w, r, h.cfgStore, rErr.status, "", rErr.detail, nil)
			return
		}
		writeServiceError(w, r, h.cfgStore, err)
		return
	}

	opt, modelUsed, durationMs, err := h.client.Optimize(r.Context(), promptoptimizer.OptimizeParams{
		APIURL:         apiURL,
		APIKey:         apiKey,
		Model:          model,
		Request:        req,
		SystemPrompt:   h.client.LoadSystemPrompt(),
		TimeoutSeconds: timeoutSec,
	})
	if err != nil {
		var toErr *promptoptimizer.ErrTimeout
		if errors.As(err, &toErr) {
			writeRouteError(w, r, h.cfgStore, http.StatusGatewayTimeout, "timeout_error", toErr.Message, nil)
			return
		}
		var upErr *promptoptimizer.UpstreamError
		if errors.As(err, &upErr) {
			writeRouteError(w, r, h.cfgStore, http.StatusBadGateway, "upstream_error", upErr.Message, nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusBadGateway, "upstream_error", "Prompt optimizer failed", nil)
		return
	}

	middleware.WriteJSON(w, http.StatusOK, assistant.PromptOptimizeResponse{
		OptimizedPrompt: opt,
		Model:           modelUsed,
		DurationMs:      durationMs,
	})
}

// Health handles POST /api/prompt/optimizer-health.
func (h *PromptHandler) Health(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := assistant.DecodeCredentialProbeRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}

	optCfg, lErr := h.settings.LoadPromptOptimizerSettings(r.Context())
	defModel := "gpt-4o-mini"
	if lErr == nil && strings.TrimSpace(optCfg.Model) != "" {
		defModel = strings.TrimSpace(optCfg.Model)
	}
	useCreds := req != nil && req.UseCredentials
	apiURL, model, timeoutSec, apiKey, rErr := h.resolveOptimizerRuntime(r.Context(), useCreds)
	if rErr != nil {
		code := http.StatusBadRequest
		detail := rErr.Error()
		var prErr *promptRuntimeError
		if errors.As(rErr, &prErr) {
			code = prErr.status
			detail = prErr.detail
		}
		middleware.WriteJSON(w, http.StatusOK, assistant.PromptOptimizerHealthResponse{
			Status:     "error",
			Message:    detail,
			Model:      defModel,
			DurationMs: 0,
			StatusCode: &code,
		})
		return
	}

	res := h.client.Probe(r.Context(), apiURL, apiKey, model, timeoutSec)
	middleware.WriteJSON(w, http.StatusOK, res)
}
