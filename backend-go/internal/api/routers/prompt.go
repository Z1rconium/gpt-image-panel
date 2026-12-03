package routers

import (
	"errors"
	"net/http"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
)

// PromptHandler serves the 4 P4 prompt optimizer HTTP routes.
type PromptHandler struct {
	cfgStore *config.Store
	svc      *assistantsvc.Service
}

// NewPromptHandler constructs a PromptHandler.
func NewPromptHandler(cfgStore *config.Store, svc *assistantsvc.Service) *PromptHandler {
	return &PromptHandler{cfgStore: cfgStore, svc: svc}
}

// GetSystemPrompt handles GET /api/prompt/optimizer-system-prompt.
func (h *PromptHandler) GetSystemPrompt(w http.ResponseWriter, r *http.Request) {
	middleware.WriteJSON(w, http.StatusOK, h.svc.GetOptimizerSystemPrompt())
}

// UpdateSystemPrompt handles POST /api/prompt/optimizer-system-prompt.
func (h *PromptHandler) UpdateSystemPrompt(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, err := assistant.DecodePromptOptimizerSystemPromptRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, svcErr := h.svc.UpdateOptimizerSystemPrompt(req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// Optimize handles POST /api/prompt/optimize.
func (h *PromptHandler) Optimize(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, err := assistant.DecodePromptOptimizeRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, svcErr := h.svc.OptimizePrompt(r.Context(), req)
	if svcErr != nil {
		var domErr *coreerrors.DomainError
		if errors.As(svcErr, &domErr) {
			switch domErr.StatusCode() {
			case http.StatusGatewayTimeout:
				writeRouteError(w, r, h.cfgStore, http.StatusGatewayTimeout, "timeout_error", domErr.Detail, nil)
				return
			case http.StatusBadGateway:
				writeRouteError(w, r, h.cfgStore, http.StatusBadGateway, "upstream_error", domErr.Detail, nil)
				return
			}
		}
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// Health handles POST /api/prompt/optimizer-health.
func (h *PromptHandler) Health(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	req, err := assistant.DecodeCredentialProbeRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	useCreds := req != nil && req.UseCredentials
	middleware.WriteJSON(w, http.StatusOK, h.svc.PromptOptimizerHealth(r.Context(), useCreds))
}
