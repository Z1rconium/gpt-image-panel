package assistant

import (
	"context"
	"net/http"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	settingsservice "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/settings"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const AgentSnapshotVersion = 1

// AssistantRuntime holds the resolved endpoint, credentials, model, and timeout for an AI Assistant call.
type AssistantRuntime struct {
	APIURL         string
	APIKey         string
	APIPath        string
	Endpoint       string
	Model          string
	TimeoutSeconds int
}

// AgentRuntime extends AssistantRuntime with Agent-specific execution limits and toggles.
type AgentRuntime struct {
	Assistant          AssistantRuntime
	MaxToolRounds      int
	SystemPrompt       string
	WebSearchEnabled   bool
	WebSearchSupported bool
}

func applyDraftToAIAssistant(cur settingsstore.AIAssistantSettings, draft *settingsschema.AIAssistantSettingsRequest) settingsstore.AIAssistantSettings {
	out := cur
	if draft == nil {
		return out
	}
	if draft.Enabled != nil {
		out.Enabled = *draft.Enabled
	}
	if draft.VisionModel != nil {
		out.VisionModel = strings.TrimSpace(*draft.VisionModel)
	}
	if draft.AgentEnabled != nil {
		out.AgentEnabled = *draft.AgentEnabled
	}
	if draft.AgentModel != nil {
		out.AgentModel = strings.TrimSpace(*draft.AgentModel)
	}
	if draft.AgentMaxToolRounds != nil {
		out.AgentMaxToolRounds = *draft.AgentMaxToolRounds
	}
	if draft.AgentSystemPrompt != nil {
		out.AgentSystemPrompt = strings.TrimSpace(*draft.AgentSystemPrompt)
	}
	if draft.AgentWebSearchEnabled != nil {
		out.AgentWebSearchEnabled = *draft.AgentWebSearchEnabled
	}
	if draft.AgentWebSearchSupported != nil {
		out.AgentWebSearchSupp = *draft.AgentWebSearchSupported
	}
	return out
}

func resolveAssistantSecret(cfg *config.Config, rawKey, apiURL string) (string, error) {
	trimmed := strings.TrimSpace(rawKey)
	if trimmed == "" {
		return "", &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Prompt Optimizer API key is not configured for AI Assistant",
		}
	}
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return "", &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
	}
	if envName, isEnv := secrets.GetEnvVarRefName(trimmed); isEnv && !reg.HasSecretID(trimmed) {
		val, rerr := reg.ResolveSecretReference(trimmed, secrets.PurposePromptOptimizer, apiURL, "Prompt Optimizer API Key")
		if rerr != nil {
			return "", &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: rerr.Error(), Err: rerr}
		}
		if strings.TrimSpace(val) == "" {
			return "", &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "Prompt Optimizer API Key environment variable " + envName + " is not set or empty for AI Assistant. Set it in the server environment.",
			}
		}
		return strings.TrimSpace(val), nil
	}
	val, rerr := reg.ResolveSecretReference(trimmed, secrets.PurposePromptOptimizer, apiURL, "Prompt Optimizer API Key")
	if rerr != nil {
		return "", &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: rerr.Error(), Err: rerr}
	}
	if strings.TrimSpace(val) == "" {
		return "", &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Prompt Optimizer API key is not configured for AI Assistant",
		}
	}
	return strings.TrimSpace(val), nil
}

// ResolveRuntime resolves the configured AI Assistant endpoint, credentials, and model.
func (s *Service) ResolveRuntime(
	ctx context.Context,
	vision bool,
	agent bool,
	draft *settingsschema.AIAssistantSettingsRequest,
) (AssistantRuntime, settingsstore.AIAssistantSettings, error) {
	var cfg *config.Config
	if s.cfgStore != nil {
		cfg = s.cfgStore.Load()
	}
	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return AssistantRuntime{}, settingsstore.AIAssistantSettings{}, err
	}
	aiAssist := applyDraftToAIAssistant(st.AIAssistant, draft)
	if !aiAssist.Enabled {
		return AssistantRuntime{}, aiAssist, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "AI Assistant is not enabled",
		}
	}
	if agent && !aiAssist.AgentEnabled {
		return AssistantRuntime{}, aiAssist, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Agent mode is not enabled",
		}
	}

	apiURL, apiPath := settingsservice.AssistantEndpointFromOptimizerURL(st.PromptOptimizer.APIURL)
	if strings.TrimSpace(apiURL) == "" {
		return AssistantRuntime{}, aiAssist, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Prompt Optimizer endpoint URL is not configured for AI Assistant",
		}
	}
	apiKey, err := resolveAssistantSecret(cfg, st.PromptOptimizer.APIKey, apiURL)
	if err != nil {
		return AssistantRuntime{}, aiAssist, err
	}
	apiPath = assistantclient.NormalizeAPIPath(apiPath)
	endpoint, err := assistantclient.ValidateEndpointWithPool(ctx, s.pool, apiURL, apiPath)
	if err != nil {
		return AssistantRuntime{}, aiAssist, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: err.Error(),
			Err:    err,
		}
	}

	optModel := strings.TrimSpace(st.PromptOptimizer.Model)
	if optModel == "" && cfg != nil {
		optModel = strings.TrimSpace(cfg.PromptOptimizerModel)
	}
	model := optModel
	switch {
	case agent && strings.TrimSpace(aiAssist.AgentModel) != "":
		model = strings.TrimSpace(aiAssist.AgentModel)
	case !agent && vision && strings.TrimSpace(aiAssist.VisionModel) != "":
		model = strings.TrimSpace(aiAssist.VisionModel)
	}
	if model == "" {
		return AssistantRuntime{}, aiAssist, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "AI Assistant model is not configured",
		}
	}

	timeoutSec := st.PromptOptimizer.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 60
		if cfg != nil && cfg.PromptOptimizerTimeoutSeconds > 0 {
			timeoutSec = cfg.PromptOptimizerTimeoutSeconds
		}
	}
	return AssistantRuntime{
		APIURL:         apiURL,
		APIKey:         apiKey,
		APIPath:        apiPath,
		Endpoint:       endpoint,
		Model:          model,
		TimeoutSeconds: timeoutSec,
	}, aiAssist, nil
}

// BuildAgentExecutionSnapshot returns the credential-free snapshot stored on accepted agent turns.
func BuildAgentExecutionSnapshot(rt AgentRuntime) map[string]any {
	return map[string]any{
		"version": AgentSnapshotVersion,
		"assistant": map[string]any{
			"api_url":         rt.Assistant.APIURL,
			"api_path":        rt.Assistant.APIPath,
			"model":           rt.Assistant.Model,
			"timeout_seconds": rt.Assistant.TimeoutSeconds,
		},
		"max_tool_rounds": rt.MaxToolRounds,
		"system_prompt":   rt.SystemPrompt,
		"web_search": map[string]any{
			"enabled":   rt.WebSearchEnabled,
			"supported": rt.WebSearchSupported,
		},
	}
}

// ResolveAgentRuntime resolves the Agent runtime, pinning non-secret settings to snapshot when provided.
func (s *Service) ResolveAgentRuntime(ctx context.Context, snapshot map[string]any) (AgentRuntime, error) {
	rt, aiAssist, err := s.ResolveRuntime(ctx, false, true, nil)
	if err != nil {
		return AgentRuntime{}, err
	}
	rounds := aiAssist.AgentMaxToolRounds
	if rounds <= 0 {
		rounds = 1
	}
	agent := AgentRuntime{
		Assistant:          rt,
		MaxToolRounds:      rounds,
		SystemPrompt:       aiAssist.AgentSystemPrompt,
		WebSearchEnabled:   aiAssist.AgentWebSearchEnabled,
		WebSearchSupported: aiAssist.AgentWebSearchSupp,
	}

	pinned, ok := snapshot["assistant"].(map[string]any)
	ver := 0
	switch v := snapshot["version"].(type) {
	case int:
		ver = v
	case int64:
		ver = int(v)
	case float64:
		ver = int(v)
	}
	if len(snapshot) == 0 || !ok || ver != AgentSnapshotVersion {
		return agent, nil
	}

	pinnedURL, _ := pinned["api_url"].(string)
	if !secrets.SameOrigin(rt.APIURL, pinnedURL) {
		return AgentRuntime{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "The Agent endpoint changed after this turn was accepted. Start a new turn to use the new endpoint.",
		}
	}
	pinnedPath, _ := pinned["api_path"].(string)
	endpoint, err := assistantclient.ValidateEndpointWithPool(ctx, s.pool, pinnedURL, pinnedPath)
	if err != nil {
		return AgentRuntime{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: err.Error(),
			Err:    err,
		}
	}
	pinnedModel, _ := pinned["model"].(string)
	if strings.TrimSpace(pinnedModel) == "" {
		pinnedModel = rt.Model
	}
	pinnedTimeout := rt.TimeoutSeconds
	switch tv := pinned["timeout_seconds"].(type) {
	case int:
		if tv > 0 {
			pinnedTimeout = tv
		}
	case int64:
		if tv > 0 {
			pinnedTimeout = int(tv)
		}
	case float64:
		if int(tv) > 0 {
			pinnedTimeout = int(tv)
		}
	}
	pinnedRounds := agent.MaxToolRounds
	switch rv := snapshot["max_tool_rounds"].(type) {
	case int:
		if rv > 0 {
			pinnedRounds = rv
		}
	case float64:
		if int(rv) > 0 {
			pinnedRounds = int(rv)
		}
	}
	pinnedSys := agent.SystemPrompt
	if sp, has := snapshot["system_prompt"].(string); has {
		pinnedSys = sp
	}
	wsEnabled, wsSupported := false, false
	if ws, ok := snapshot["web_search"].(map[string]any); ok {
		wsEnabled, _ = ws["enabled"].(bool)
		wsSupported, _ = ws["supported"].(bool)
	}
	return AgentRuntime{
		Assistant: AssistantRuntime{
			APIURL:         pinnedURL,
			APIKey:         rt.APIKey,
			APIPath:        assistantclient.NormalizeAPIPath(pinnedPath),
			Endpoint:       endpoint,
			Model:          pinnedModel,
			TimeoutSeconds: pinnedTimeout,
		},
		MaxToolRounds:      pinnedRounds,
		SystemPrompt:       pinnedSys,
		WebSearchEnabled:   wsEnabled,
		WebSearchSupported: wsSupported,
	}, nil
}

// EffectiveHealthModel returns the configured model label for reporting /api/assistant/health errors.
func (s *Service) EffectiveHealthModel(ctx context.Context) string {
	var cfg *config.Config
	if s.cfgStore != nil {
		cfg = s.cfgStore.Load()
	}
	if s.settings != nil {
		if opt, err := s.settings.LoadPromptOptimizerSettings(ctx); err == nil {
			if m := strings.TrimSpace(opt.Model); m != "" {
				return m
			}
		}
	}
	if cfg != nil && strings.TrimSpace(cfg.PromptOptimizerModel) != "" {
		return strings.TrimSpace(cfg.PromptOptimizerModel)
	}
	return "gpt-4o-mini"
}
