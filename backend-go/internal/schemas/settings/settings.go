package settings

import (
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const MaskedSecretValue = "********"

// R2BackupSettings holds normalized Cloudflare R2 backup settings persisted in settings_kv.
type R2BackupSettings struct {
	Enabled           bool   `json:"enabled"`
	EndpointURL       string `json:"endpoint_url"`
	BucketName        string `json:"bucket_name"`
	Region            string `json:"region"`
	KeyPrefix         string `json:"key_prefix"`
	AccessKeyID       string `json:"access_key_id"`
	SecretAccessKey   string `json:"secret_access_key"`
	SyncIntervalHours int    `json:"sync_interval_hours"`
}

// NodeImageSettings holds normalized NodeImage upload settings persisted in settings_kv.
type NodeImageSettings struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"api_key"`
}

// NormalizeR2KeyPrefix normalizes an R2 prefix to "" or "<trimmed>/".
func NormalizeR2KeyPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	rawParts := strings.Split(strings.Trim(trimmed, "/"), "/")
	var parts []string
	for _, p := range rawParts {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "/") + "/"
}

var (
	allowedAPIPaths = []string{
		apipaths.DefaultAPIPath,
		apipaths.ResponsesAPIPath,
		apipaths.ChatCompletionsAPIPath,
	}
	allowedAssistantAPIPaths = []string{
		apipaths.ChatCompletionsAPIPath,
		apipaths.ResponsesAPIPath,
	}
	allowedResponseFormats = []string{"", "url", "b64_json"}
	allowedProviderKinds   = []string{apipaths.ProviderKindOpenAI, apipaths.ProviderKindAsyncJSON}

	settingsRequestFields = map[string]struct{}{
		"active_preset_id":        {},
		"preset_name":             {},
		"api_url":                 {},
		"api_key":                 {},
		"api_path":                {},
		"default_model":           {},
		"default_response_format": {},
		"supports_mask":           {},
		"prompt_guard":            {},
		"provider_kind":           {},
		"provider_config":         {},
		"upstream_socks5_proxy":   {},
		"webhook_url":             {},
		"prompt_optimizer":        {},
		"ai_assistant":            {},
		"r2_backup":               {},
		"nodeimage":               {},
	}

	promptOptimizerFields = map[string]struct{}{
		"enabled":         {},
		"api_url":         {},
		"model":           {},
		"timeout_seconds": {},
		"api_key":         {},
	}

	aiAssistantFields = map[string]struct{}{
		"enabled":                    {},
		"api_url":                    {},
		"model":                      {},
		"vision_model":               {},
		"agent_enabled":              {},
		"agent_model":                {},
		"agent_max_tool_rounds":      {},
		"agent_system_prompt":        {},
		"agent_web_search_enabled":   {},
		"agent_web_search_supported": {},
		"timeout_seconds":            {},
		"api_path":                   {},
		"api_key":                    {},
		"use_credentials":            {},
	}

	r2BackupFields = map[string]struct{}{
		"enabled":             {},
		"endpoint_url":        {},
		"bucket_name":         {},
		"region":              {},
		"key_prefix":          {},
		"sync_interval_hours": {},
		"access_key_id":       {},
		"secret_access_key":   {},
		"use_credentials":     {},
	}

	nodeImageFields = map[string]struct{}{
		"enabled": {},
		"api_key": {},
	}
)

// ImageUploadLimitsResponse mirrors ImageUploadLimitsResponse.
type ImageUploadLimitsResponse struct {
	MaxFileSizeBytes int64 `json:"max_file_size_bytes"`
	MaxImagePixels   int   `json:"max_image_pixels"`
}

// PromptOptimizerSettingsResponse mirrors PromptOptimizerSettingsResponse.
type PromptOptimizerSettingsResponse struct {
	Enabled        bool    `json:"enabled"`
	APIURL         string  `json:"api_url"`
	Model          string  `json:"model"`
	TimeoutSeconds int     `json:"timeout_seconds"`
	APIKeyMasked   string  `json:"api_key_masked"`
	HasAPIKey      bool    `json:"has_api_key"`
	APIKeySource   string  `json:"api_key_source"`
	APIKeyEnvVar   *string `json:"api_key_env_var"`
	APIKeySecretID *string `json:"api_key_secret_id"`
}

// AIAssistantSettingsResponse mirrors AIAssistantSettingsResponse.
type AIAssistantSettingsResponse struct {
	Enabled                 bool    `json:"enabled"`
	APIURL                  string  `json:"api_url"`
	Model                   string  `json:"model"`
	VisionModel             string  `json:"vision_model"`
	AgentEnabled            bool    `json:"agent_enabled"`
	AgentModel              string  `json:"agent_model"`
	AgentMaxToolRounds      int     `json:"agent_max_tool_rounds"`
	AgentSystemPrompt       string  `json:"agent_system_prompt"`
	AgentWebSearchEnabled   bool    `json:"agent_web_search_enabled"`
	AgentWebSearchSupported bool    `json:"agent_web_search_supported"`
	TimeoutSeconds          int     `json:"timeout_seconds"`
	APIPath                 string  `json:"api_path"`
	APIKeyMasked            string  `json:"api_key_masked"`
	HasAPIKey               bool    `json:"has_api_key"`
	APIKeySource            string  `json:"api_key_source"`
	APIKeyEnvVar            *string `json:"api_key_env_var"`
	APIKeySecretID          *string `json:"api_key_secret_id"`
}

// R2BackupSettingsResponse mirrors R2BackupSettingsResponse.
type R2BackupSettingsResponse struct {
	Enabled                 bool    `json:"enabled"`
	EndpointURL             string  `json:"endpoint_url"`
	BucketName              string  `json:"bucket_name"`
	Region                  string  `json:"region"`
	KeyPrefix               string  `json:"key_prefix"`
	SyncIntervalHours       int     `json:"sync_interval_hours"`
	AccessKeyIDMasked       string  `json:"access_key_id_masked"`
	HasAccessKeyID          bool    `json:"has_access_key_id"`
	AccessKeyIDSource       string  `json:"access_key_id_source"`
	AccessKeyIDEnvVar       *string `json:"access_key_id_env_var"`
	AccessKeyIDSecretID     *string `json:"access_key_id_secret_id"`
	SecretAccessKeyMasked   string  `json:"secret_access_key_masked"`
	HasSecretAccessKey      bool    `json:"has_secret_access_key"`
	SecretAccessKeySource   string  `json:"secret_access_key_source"`
	SecretAccessKeyEnvVar   *string `json:"secret_access_key_env_var"`
	SecretAccessKeySecretID *string `json:"secret_access_key_secret_id"`
}

// NodeImageSettingsResponse mirrors NodeImageSettingsResponse.
type NodeImageSettingsResponse struct {
	Enabled          bool    `json:"enabled"`
	APIKeyMasked     string  `json:"api_key_masked"`
	HasAPIKey        bool    `json:"has_api_key"`
	APIKeyResolvable bool    `json:"api_key_resolvable"`
	APIKeySource     string  `json:"api_key_source"`
	APIKeyEnvVar     *string `json:"api_key_env_var"`
	APIKeySecretID   *string `json:"api_key_secret_id"`
}

// SettingsResponse mirrors SettingsResponse.
type SettingsResponse struct {
	ActivePresetID            string                          `json:"active_preset_id"`
	APIURL                    string                          `json:"api_url"`
	APIKeyMasked              string                          `json:"api_key_masked"`
	HasAPIKey                 bool                            `json:"has_api_key"`
	APIKeySource              string                          `json:"api_key_source"`
	APIKeyEnvVar              *string                         `json:"api_key_env_var"`
	APIKeySecretID            *string                         `json:"api_key_secret_id"`
	APIPath                   string                          `json:"api_path"`
	DefaultModel              string                          `json:"default_model"`
	DefaultResponseFormat     string                          `json:"default_response_format"`
	SupportsMask              bool                            `json:"supports_mask"`
	PromptGuard               bool                            `json:"prompt_guard"`
	ProviderKind              string                          `json:"provider_kind"`
	ProviderCapabilities      map[string]any                  `json:"provider_capabilities"`
	HasUpstreamSocks5Proxy    bool                            `json:"has_upstream_socks5_proxy"`
	UpstreamSocks5ProxyMasked string                          `json:"upstream_socks5_proxy_masked"`
	HasWebhookURL             bool                            `json:"has_webhook_url"`
	WebhookURLMasked          string                          `json:"webhook_url_masked"`
	Presets                   []ApiPresetResponse             `json:"presets"`
	PromptOptimizer           PromptOptimizerSettingsResponse `json:"prompt_optimizer"`
	AIAssistant               AIAssistantSettingsResponse     `json:"ai_assistant"`
	R2Backup                  R2BackupSettingsResponse        `json:"r2_backup"`
	NodeImage                 NodeImageSettingsResponse       `json:"nodeimage"`
	ImageUploadLimits         ImageUploadLimitsResponse       `json:"image_upload_limits"`
}

// PromptOptimizerSettingsRequest mirrors PromptOptimizerSettingsRequest.
type PromptOptimizerSettingsRequest struct {
	Enabled        *bool   `json:"enabled"`
	APIURL         *string `json:"api_url"`
	Model          *string `json:"model"`
	TimeoutSeconds *int    `json:"timeout_seconds"`
	APIKey         *string `json:"api_key"`
}

// AIAssistantSettingsRequest mirrors AIAssistantSettingsRequest.
type AIAssistantSettingsRequest struct {
	Enabled                 *bool   `json:"enabled"`
	APIURL                  *string `json:"api_url"`
	Model                   *string `json:"model"`
	VisionModel             *string `json:"vision_model"`
	AgentEnabled            *bool   `json:"agent_enabled"`
	AgentModel              *string `json:"agent_model"`
	AgentMaxToolRounds      *int    `json:"agent_max_tool_rounds"`
	AgentSystemPrompt       *string `json:"agent_system_prompt"`
	AgentWebSearchEnabled   *bool   `json:"agent_web_search_enabled"`
	AgentWebSearchSupported *bool   `json:"agent_web_search_supported"`
	TimeoutSeconds          *int    `json:"timeout_seconds"`
	APIPath                 *string `json:"api_path"`
	APIKey                  *string `json:"api_key"`
	UseCredentials          bool    `json:"use_credentials"`
}

// R2BackupSettingsRequest mirrors R2BackupSettingsRequest.
type R2BackupSettingsRequest struct {
	Enabled           *bool   `json:"enabled"`
	EndpointURL       *string `json:"endpoint_url"`
	BucketName        *string `json:"bucket_name"`
	Region            *string `json:"region"`
	KeyPrefix         *string `json:"key_prefix"`
	SyncIntervalHours *int    `json:"sync_interval_hours"`
	AccessKeyID       *string `json:"access_key_id"`
	SecretAccessKey   *string `json:"secret_access_key"`
	UseCredentials    bool    `json:"use_credentials"`
}

// NodeImageSettingsRequest mirrors NodeImageSettingsRequest.
type NodeImageSettingsRequest struct {
	Enabled *bool   `json:"enabled"`
	APIKey  *string `json:"api_key"`
}

// SettingsRequest mirrors SettingsRequest.
type SettingsRequest struct {
	ActivePresetID        *string                         `json:"active_preset_id"`
	PresetName            *string                         `json:"preset_name"`
	APIURL                string                          `json:"api_url"`
	APIKey                *string                         `json:"api_key"`
	APIPath               string                          `json:"api_path"`
	DefaultModel          *string                         `json:"default_model"`
	DefaultResponseFormat *string                         `json:"default_response_format"`
	SupportsMask          *bool                           `json:"supports_mask"`
	PromptGuard           *bool                           `json:"prompt_guard"`
	ProviderKind          *string                         `json:"provider_kind"`
	ProviderConfig        map[string]any                  `json:"provider_config"`
	UpstreamSocks5Proxy   *string                         `json:"upstream_socks5_proxy"`
	WebhookURL            *string                         `json:"webhook_url"`
	PromptOptimizer       *PromptOptimizerSettingsRequest `json:"prompt_optimizer"`
	AIAssistant           *AIAssistantSettingsRequest     `json:"ai_assistant"`
	R2Backup              *R2BackupSettingsRequest        `json:"r2_backup"`
	NodeImage             *NodeImageSettingsRequest       `json:"nodeimage"`
}

func parseOptString(obj map[string]any, key string, maxLen int, prefix []string, errs *validate.ValidationErrors) (*string, bool) {
	v, exists := obj[key]
	if !exists || v == nil {
		return nil, true
	}
	loc := append(append([]string{}, prefix...), key)
	s, ok := validate.AsString(v, loc, errs)
	if !ok {
		return nil, false
	}
	if maxLen > 0 && !validate.CheckStringBounds(s, 0, maxLen, nil, loc, errs) {
		return nil, false
	}
	return &s, true
}

func parseOptBool(obj map[string]any, key string, prefix []string, errs *validate.ValidationErrors) (*bool, bool) {
	v, exists := obj[key]
	if !exists || v == nil {
		return nil, true
	}
	loc := append(append([]string{}, prefix...), key)
	b, ok := validate.AsBoolLax(v, loc, errs)
	if !ok {
		return nil, false
	}
	return &b, true
}

func parseOptIntBounds(obj map[string]any, key string, minV, maxV int64, hasMin, hasMax bool, prefix []string, errs *validate.ValidationErrors) (*int, bool) {
	v, exists := obj[key]
	if !exists || v == nil {
		return nil, true
	}
	loc := append(append([]string{}, prefix...), key)
	i, ok := validate.AsIntLax(v, loc, errs)
	if !ok {
		return nil, false
	}
	if !validate.CheckIntBounds(i, minV, maxV, hasMin, hasMax, loc, errs) {
		return nil, false
	}
	val := int(i)
	return &val, true
}

func parseSecretField(
	reg *secrets.Registry,
	raw *string,
	fieldName string,
	allowMasked bool,
	normalizer func(string) (string, error),
	loc []string,
	errs *validate.ValidationErrors,
) *string {
	if raw == nil {
		return nil
	}
	if allowMasked && strings.TrimSpace(*raw) == MaskedSecretValue {
		v := MaskedSecretValue
		return &v
	}
	norm, err := reg.NormalizeSecretEnvRefOrPlaintext(*raw, fieldName, normalizer)
	if err != nil {
		errs.Add(err.Error(), loc...)
		return nil
	}
	return &norm
}

func parseProviderConfigField(obj map[string]any, prefix []string, errs *validate.ValidationErrors) (map[string]any, bool) {
	v, exists := obj["provider_config"]
	if !exists || v == nil {
		return nil, true
	}
	loc := append(append([]string{}, prefix...), "provider_config")
	res, err := provider.ResolveProviderConfig(v)
	if err != nil {
		if ve, ok := err.(*validate.ValidationErrors); ok {
			for _, iss := range ve.Issues {
				fullLoc := append(append([]string{}, loc...), iss.Loc...)
				errs.Add(iss.Msg, fullLoc...)
			}
		} else {
			errs.Add(err.Error(), loc...)
		}
		return nil, false
	}
	return res.Snapshot, true
}

// DecodeSettingsRequest strictly decodes and validates SettingsRequest.
func DecodeSettingsRequest(raw []byte, cfg *config.Config) (*SettingsRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return nil, err
	}
	errs := validate.NewJSONErrors(raw)
	validate.CheckAllowedFields(obj, settingsRequestFields, nil, errs)

	req := &SettingsRequest{
		APIPath: apipaths.DefaultAPIPath,
	}
	req.ActivePresetID, _ = parseOptString(obj, "active_preset_id", 128, nil, errs)
	req.PresetName, _ = parseOptString(obj, "preset_name", 160, nil, errs)

	if v, ok := obj["api_url"]; !ok {
		errs.Add("Field required", "api_url")
	} else if v == nil {
		errs.Add("Input should be a valid string", "api_url")
	} else if s, ok := validate.AsString(v, []string{"api_url"}, errs); ok {
		if validate.CheckStringBounds(s, 1, 2048, nil, []string{"api_url"}, errs) {
			norm, uerr := validators.NormalizeUpstreamBaseURL(s)
			if uerr != nil {
				errs.Add(uerr.Error(), "api_url")
			} else {
				req.APIURL = norm
			}
		}
	}

	if ak, ok := parseOptString(obj, "api_key", 8192, nil, errs); ok {
		req.APIKey = parseSecretField(reg, ak, "API key", false, nil, []string{"api_key"}, errs)
	}

	if v, exists := obj["api_path"]; exists && v != nil {
		if s, ok := validate.AsString(v, []string{"api_path"}, errs); ok {
			if validate.CheckLiteral(s, allowedAPIPaths, []string{"api_path"}, errs) {
				req.APIPath = s
			}
		}
	} else if exists && v == nil {
		validate.CheckLiteral("", allowedAPIPaths, []string{"api_path"}, errs)
	}

	req.DefaultModel, _ = parseOptString(obj, "default_model", 200, nil, errs)
	if drf, ok := parseOptString(obj, "default_response_format", 0, nil, errs); ok && drf != nil {
		if validate.CheckLiteral(*drf, allowedResponseFormats, []string{"default_response_format"}, errs) {
			req.DefaultResponseFormat = drf
		}
	}
	req.SupportsMask, _ = parseOptBool(obj, "supports_mask", nil, errs)
	req.PromptGuard, _ = parseOptBool(obj, "prompt_guard", nil, errs)
	if pk, ok := parseOptString(obj, "provider_kind", 0, nil, errs); ok && pk != nil {
		if validate.CheckLiteral(*pk, allowedProviderKinds, []string{"provider_kind"}, errs) {
			req.ProviderKind = pk
		}
	}
	req.ProviderConfig, _ = parseProviderConfigField(obj, nil, errs)

	if sp, ok := parseOptString(obj, "upstream_socks5_proxy", 2048, nil, errs); ok {
		req.UpstreamSocks5Proxy = parseSecretField(reg, sp, "SOCKS5 proxy URL", false, validators.NormalizeSocks5ProxyURL, []string{"upstream_socks5_proxy"}, errs)
	}
	if wh, ok := parseOptString(obj, "webhook_url", 2048, nil, errs); ok {
		req.WebhookURL = parseSecretField(reg, wh, "Webhook URL", false, validators.NormalizeWebhookURL, []string{"webhook_url"}, errs)
	}

	if v, exists := obj["prompt_optimizer"]; exists && v != nil {
		sub, ok := v.(map[string]any)
		if !ok {
			errs.Add("Input should be a valid dictionary or instance of PromptOptimizerSettingsRequest", "prompt_optimizer")
		} else {
			req.PromptOptimizer = decodePromptOptimizerObj(sub, reg, []string{"prompt_optimizer"}, errs)
		}
	}
	if v, exists := obj["ai_assistant"]; exists && v != nil {
		sub, ok := v.(map[string]any)
		if !ok {
			errs.Add("Input should be a valid dictionary or instance of AIAssistantSettingsRequest", "ai_assistant")
		} else {
			req.AIAssistant = decodeAIAssistantObj(sub, reg, []string{"ai_assistant"}, errs)
		}
	}
	if v, exists := obj["r2_backup"]; exists && v != nil {
		sub, ok := v.(map[string]any)
		if !ok {
			errs.Add("Input should be a valid dictionary or instance of R2BackupSettingsRequest", "r2_backup")
		} else {
			req.R2Backup = decodeR2BackupObj(sub, reg, []string{"r2_backup"}, errs)
		}
	}
	if v, exists := obj["nodeimage"]; exists && v != nil {
		sub, ok := v.(map[string]any)
		if !ok {
			errs.Add("Input should be a valid dictionary or instance of NodeImageSettingsRequest", "nodeimage")
		} else {
			req.NodeImage = decodeNodeImageObj(sub, reg, []string{"nodeimage"}, errs)
		}
	}

	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

func decodePromptOptimizerObj(obj map[string]any, reg *secrets.Registry, prefix []string, errs *validate.ValidationErrors) *PromptOptimizerSettingsRequest {
	validate.CheckAllowedFields(obj, promptOptimizerFields, prefix, errs)
	req := &PromptOptimizerSettingsRequest{}
	req.Enabled, _ = parseOptBool(obj, "enabled", prefix, errs)
	if u, ok := parseOptString(obj, "api_url", 2048, prefix, errs); ok && u != nil {
		loc := append(append([]string{}, prefix...), "api_url")
		if strings.TrimSpace(*u) == "" {
			empty := ""
			req.APIURL = &empty
		} else if norm, uerr := validators.NormalizeUpstreamBaseURL(*u); uerr != nil {
			errs.Add(uerr.Error(), loc...)
		} else {
			req.APIURL = &norm
		}
	}
	req.Model, _ = parseOptString(obj, "model", 200, prefix, errs)
	req.TimeoutSeconds, _ = parseOptIntBounds(obj, "timeout_seconds", 1, 0, true, false, prefix, errs)
	if ak, ok := parseOptString(obj, "api_key", 8192, prefix, errs); ok {
		loc := append(append([]string{}, prefix...), "api_key")
		req.APIKey = parseSecretField(reg, ak, "Prompt optimizer API key", false, nil, loc, errs)
	}
	return req
}

func decodeAIAssistantObj(obj map[string]any, reg *secrets.Registry, prefix []string, errs *validate.ValidationErrors) *AIAssistantSettingsRequest {
	validate.CheckAllowedFields(obj, aiAssistantFields, prefix, errs)
	req := &AIAssistantSettingsRequest{}
	req.Enabled, _ = parseOptBool(obj, "enabled", prefix, errs)
	if u, ok := parseOptString(obj, "api_url", 2048, prefix, errs); ok && u != nil {
		loc := append(append([]string{}, prefix...), "api_url")
		if strings.TrimSpace(*u) == "" {
			empty := ""
			req.APIURL = &empty
		} else if norm, uerr := validators.NormalizeUpstreamBaseURL(*u); uerr != nil {
			errs.Add(uerr.Error(), loc...)
		} else {
			req.APIURL = &norm
		}
	}
	req.Model, _ = parseOptString(obj, "model", 200, prefix, errs)
	req.VisionModel, _ = parseOptString(obj, "vision_model", 200, prefix, errs)
	req.AgentEnabled, _ = parseOptBool(obj, "agent_enabled", prefix, errs)
	req.AgentModel, _ = parseOptString(obj, "agent_model", 200, prefix, errs)
	req.AgentMaxToolRounds, _ = parseOptIntBounds(obj, "agent_max_tool_rounds", 1, 64, true, true, prefix, errs)
	req.AgentSystemPrompt, _ = parseOptString(obj, "agent_system_prompt", 4000, prefix, errs)
	req.AgentWebSearchEnabled, _ = parseOptBool(obj, "agent_web_search_enabled", prefix, errs)
	req.AgentWebSearchSupported, _ = parseOptBool(obj, "agent_web_search_supported", prefix, errs)
	req.TimeoutSeconds, _ = parseOptIntBounds(obj, "timeout_seconds", 1, 0, true, false, prefix, errs)
	if ap, ok := parseOptString(obj, "api_path", 0, prefix, errs); ok && ap != nil {
		loc := append(append([]string{}, prefix...), "api_path")
		if validate.CheckLiteral(*ap, allowedAssistantAPIPaths, loc, errs) {
			req.APIPath = ap
		}
	}
	if ak, ok := parseOptString(obj, "api_key", 8192, prefix, errs); ok {
		loc := append(append([]string{}, prefix...), "api_key")
		req.APIKey = parseSecretField(reg, ak, "deprecated AI Assistant API key", true, nil, loc, errs)
	}
	if uc, ok := parseOptBool(obj, "use_credentials", prefix, errs); ok && uc != nil {
		req.UseCredentials = *uc
	} else if v, exists := obj["use_credentials"]; exists && v == nil {
		loc := append(append([]string{}, prefix...), "use_credentials")
		errs.Add("Input should be a valid boolean", loc...)
	}
	return req
}

func decodeR2BackupObj(obj map[string]any, reg *secrets.Registry, prefix []string, errs *validate.ValidationErrors) *R2BackupSettingsRequest {
	validate.CheckAllowedFields(obj, r2BackupFields, prefix, errs)
	req := &R2BackupSettingsRequest{}
	req.Enabled, _ = parseOptBool(obj, "enabled", prefix, errs)
	if ep, ok := parseOptString(obj, "endpoint_url", 2048, prefix, errs); ok && ep != nil {
		loc := append(append([]string{}, prefix...), "endpoint_url")
		norm, uerr := validators.NormalizeR2EndpointURL(*ep)
		if uerr != nil {
			errs.Add(uerr.Error(), loc...)
		} else {
			req.EndpointURL = &norm
		}
	}
	req.BucketName, _ = parseOptString(obj, "bucket_name", 255, prefix, errs)
	req.Region, _ = parseOptString(obj, "region", 100, prefix, errs)
	req.KeyPrefix, _ = parseOptString(obj, "key_prefix", 1024, prefix, errs)
	if v, exists := obj["sync_interval_hours"]; exists && v != nil {
		loc := append(append([]string{}, prefix...), "sync_interval_hours")
		if i, ok := validate.AsStrictInt(v, loc, errs); ok {
			if validate.CheckIntBounds(i, 0, 0, true, false, loc, errs) {
				val := int(i)
				req.SyncIntervalHours = &val
			}
		}
	}
	if ak, ok := parseOptString(obj, "access_key_id", 8192, prefix, errs); ok {
		loc := append(append([]string{}, prefix...), "access_key_id")
		req.AccessKeyID = parseSecretField(reg, ak, "R2 access key ID", true, nil, loc, errs)
	}
	if sk, ok := parseOptString(obj, "secret_access_key", 8192, prefix, errs); ok {
		loc := append(append([]string{}, prefix...), "secret_access_key")
		req.SecretAccessKey = parseSecretField(reg, sk, "R2 secret access key", true, nil, loc, errs)
	}
	if uc, ok := parseOptBool(obj, "use_credentials", prefix, errs); ok && uc != nil {
		req.UseCredentials = *uc
	} else if v, exists := obj["use_credentials"]; exists && v == nil {
		loc := append(append([]string{}, prefix...), "use_credentials")
		errs.Add("Input should be a valid boolean", loc...)
	}
	return req
}

// DecodeR2BackupSettingsRequest strictly decodes a top-level R2BackupSettingsRequest.
func DecodeR2BackupSettingsRequest(raw []byte, cfg *config.Config) (*R2BackupSettingsRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return nil, err
	}
	errs := validate.NewJSONErrors(raw)
	req := decodeR2BackupObj(obj, reg, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// DecodeAIAssistantSettingsRequest strictly decodes a top-level AIAssistantSettingsRequest.
func DecodeAIAssistantSettingsRequest(raw []byte, cfg *config.Config) (*AIAssistantSettingsRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return nil, err
	}
	errs := validate.NewJSONErrors(raw)
	req := decodeAIAssistantObj(obj, reg, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

func decodeNodeImageObj(obj map[string]any, reg *secrets.Registry, prefix []string, errs *validate.ValidationErrors) *NodeImageSettingsRequest {
	validate.CheckAllowedFields(obj, nodeImageFields, prefix, errs)
	req := &NodeImageSettingsRequest{}
	req.Enabled, _ = parseOptBool(obj, "enabled", prefix, errs)
	if ak, ok := parseOptString(obj, "api_key", 8192, prefix, errs); ok {
		loc := append(append([]string{}, prefix...), "api_key")
		req.APIKey = parseSecretField(reg, ak, "NodeImage API key", true, nil, loc, errs)
	}
	return req
}

// Ensure unused fmt import isn't flagged if removed; keep fmt for future messages.
var _ = fmt.Sprintf
