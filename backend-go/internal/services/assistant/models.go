package assistant

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
)

// modelsSlotWait bounds how long a model list query waits for an Assistant slot.
const modelsSlotWait = 5 * time.Second

func modelsError(status int, code, detail string, err error) *coreerrors.DomainError {
	return &coreerrors.DomainError{Status: status, Code: code, Detail: detail, Err: err}
}

// assistantModelsDomainError carries the models classification onto a DomainError
// while keeping the redacted detail a credential resolver produced.
func assistantModelsDomainError(err error, code string) error {
	var domErr *coreerrors.DomainError
	if errors.As(err, &domErr) {
		return &coreerrors.DomainError{
			Status: domErr.StatusCode(),
			Code:   code,
			Detail: domErr.Detail,
			Err:    err,
		}
	}
	var modErr *assistantclient.ModelsError
	if errors.As(err, &modErr) {
		return modelsError(modErr.Status, modErr.Code, modErr.Message, err)
	}
	return modelsError(http.StatusBadGateway, code, "AI Assistant model list request failed", err)
}

// ListAssistantModels resolves the connection a model list query may use and
// returns the ids the endpoint advertises.
//
// The query deliberately skips the model requirements ResolveRuntime enforces:
// the whole point is to help pick a model that is not saved yet. It still
// reuses the verified settings read, resolveAssistantSecret, and the
// PurposePromptOptimizer binding check, and it never writes settings.
func (s *Service) ListAssistantModels(
	ctx context.Context,
	req assistantschema.AssistantModelsRequest,
) (assistantschema.AssistantModelsResponse, error) {
	empty := assistantschema.AssistantModelsResponse{Models: []string{}}
	if s == nil || s.settings == nil {
		return empty, modelsError(http.StatusServiceUnavailable, assistantclient.ModelsCodeNotConfigured,
			"AI Assistant settings are not available", nil)
	}
	var cfg *config.Config
	if s.cfgStore != nil {
		cfg = s.cfgStore.Load()
	}
	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return empty, err
	}

	savedAPIURL := strings.TrimSpace(st.PromptOptimizer.APIURL)

	explicitURL := req.APIURL != nil
	explicitKey := req.APIKey != nil

	// A query for the saved connection is only meaningful while the assistant is
	// enabled. A draft query (the settings drawer) supplies the connection
	// explicitly, so it works before the toggle is saved.
	if !explicitURL && !explicitKey && !st.AIAssistant.Enabled {
		return empty, modelsError(http.StatusBadRequest, assistantclient.ModelsCodeDisabled,
			"AI Assistant is not enabled", nil)
	}

	targetAPIURL := savedAPIURL
	if explicitURL {
		targetAPIURL = strings.TrimSpace(*req.APIURL)
	}
	if targetAPIURL == "" {
		return empty, modelsError(http.StatusBadRequest, assistantclient.ModelsCodeNotConfigured,
			"Prompt Optimizer endpoint URL is not configured for AI Assistant", nil)
	}
	if explicitKey && strings.TrimSpace(*req.APIKey) == "" {
		return empty, modelsError(http.StatusBadRequest, assistantclient.ModelsCodeNotConfigured,
			"Prompt Optimizer API key is not configured for AI Assistant", nil)
	}

	// Normalize the requested relay base; the stored credential is only reused
	// for the exact same base, including any relay path prefix.
	targetBase, baseErr := assistantclient.NormalizeModelsBase(targetAPIURL)
	if baseErr != nil {
		return empty, modelsError(http.StatusUnprocessableEntity, assistantclient.ModelsCodeInvalidTarget,
			baseErr.Error(), baseErr)
	}
	savedBase, savedBaseErr := assistantclient.NormalizeModelsBase(savedAPIURL)

	var apiKey string
	switch {
	case explicitKey:
		apiKey, err = resolveAssistantSecret(cfg, *req.APIKey, targetBase)
		if err != nil {
			return empty, assistantModelsDomainError(err, assistantclient.ModelsCodeInvalidTarget)
		}
	case savedBaseErr == nil && savedBase == targetBase:
		apiKey, err = resolveAssistantSecret(cfg, st.PromptOptimizer.APIKey, savedBase)
		if err != nil {
			return empty, assistantModelsDomainError(err, assistantclient.ModelsCodeNotConfigured)
		}
	default:
		// Never forward a stored credential to a different relay base.
		return empty, modelsError(http.StatusBadRequest, assistantclient.ModelsCodeKeyRequired,
			"Provide the API key configured for this endpoint before listing its models.", nil)
	}

	timeoutSeconds := st.PromptOptimizer.TimeoutSeconds
	if timeoutSeconds <= 0 {
		timeoutSeconds = 0
		if cfg != nil {
			timeoutSeconds = cfg.PromptOptimizerTimeoutSeconds
		}
	}

	var models []string
	slotErr := s.WithAgentSlot(ctx, timeoutSeconds, modelsSlotWait, func(slotCtx context.Context) error {
		list, lerr := s.client.ListModels(slotCtx, assistantclient.ModelsRequestParams{
			APIURL:         targetAPIURL,
			APIKey:         apiKey,
			TimeoutSeconds: timeoutSeconds,
		})
		if lerr != nil {
			return lerr
		}
		models = list
		return nil
	})
	if slotErr != nil {
		return empty, assistantModelsDomainError(slotErr, assistantclient.ModelsCodeUpstreamError)
	}
	if models == nil {
		models = []string{}
	}
	return assistantschema.AssistantModelsResponse{Models: models}, nil
}
