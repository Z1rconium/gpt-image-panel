package settings

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

// Service implements Settings, Presets, Provider Mapping, R2 Health, and Overall Config business logic.
type Service struct {
	cfgStore            *config.Store
	db                  *db.DB
	store               *settingsstore.Store
	pool                *httpx.ClientPool
	writeGuard          settingsstore.WriteGuard
	nowFn               func() time.Time
	lookupIPs           func(context.Context, string) ([]string, error)
	s3ClientFactory     func(r2.EffectiveSettings, int) r2.S3Client
	reloadOverallConfig func(context.Context, bool) error
}

// Option customizes Service construction.
type Option func(*Service)

// WithClientPool injects a shared httpx.ClientPool.
func WithClientPool(pool *httpx.ClientPool) Option {
	return func(s *Service) { s.pool = pool }
}

// WithNowFunc overrides wall clock lookup (for deterministic tests).
func WithNowFunc(fn func() time.Time) Option {
	return func(s *Service) { s.nowFn = fn }
}

// WithLookupIPs injects a custom DNS resolver (for tests).
func WithLookupIPs(fn func(context.Context, string) ([]string, error)) Option {
	return func(s *Service) { s.lookupIPs = fn }
}

// WithS3ClientFactory injects an S3 client factory (for R2 health tests).
func WithS3ClientFactory(fn func(r2.EffectiveSettings, int) r2.S3Client) Option {
	return func(s *Service) { s.s3ClientFactory = fn }
}

// WithReloadOverallConfig registers a hook called after PUT /api/settings/overall-config.
func WithReloadOverallConfig(fn func(context.Context, bool) error) Option {
	return func(s *Service) { s.reloadOverallConfig = fn }
}

// NewService constructs a settings Service.
func NewService(cfgStore *config.Store, database *db.DB, store *settingsstore.Store, opts ...Option) *Service {
	var pool *httpx.ClientPool
	if cfgStore != nil {
		pool = httpx.NewClientPool(cfgStore.Load())
	}
	s := &Service{
		cfgStore: cfgStore,
		db:       database,
		store:    store,
		pool:     pool,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) now() time.Time {
	return s.nowFn().UTC()
}

// AssistantEndpointFromOptimizerURL derives (api_url, api_path) from a Prompt Optimizer URL.
func AssistantEndpointFromOptimizerURL(apiURL string) (string, string) {
	val := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	for _, suffix := range []string{apipaths.ChatCompletionsAPIPath, apipaths.ResponsesAPIPath} {
		if strings.HasSuffix(val, suffix) {
			return strings.TrimRight(val[:len(val)-len(suffix)], "/"), suffix
		}
	}
	if strings.HasSuffix(val, "/responses") {
		return val, apipaths.ResponsesAPIPath
	}
	return val, apipaths.ChatCompletionsAPIPath
}

func validateSecretBindingOr422(reg *secrets.Registry, secretID string, purpose secrets.SecretPurpose, targetURL string) error {
	trimmed := strings.TrimSpace(secretID)
	if trimmed == "" || reg == nil || !reg.HasSecretID(trimmed) {
		return nil
	}
	if err := reg.ValidateSecretBinding(trimmed, purpose, targetURL); err != nil {
		return &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
	}
	return nil
}

func validatePresetSecretBinding(reg *secrets.Registry, p settingsstore.PresetRecord) error {
	return validateSecretBindingOr422(reg, p.APIKey, secrets.PurposeUpstreamAPI, p.APIURL)
}

func validateOptimizerSecretBinding(reg *secrets.Registry, opt settingsstore.PromptOptimizerSettings) error {
	return validateSecretBindingOr422(reg, opt.APIKey, secrets.PurposePromptOptimizer, opt.APIURL)
}

func validateR2SecretBindings(reg *secrets.Registry, r2Map map[string]any) error {
	endpoint, _ := r2Map["endpoint_url"].(string)
	for _, pair := range []struct {
		field   string
		purpose secrets.SecretPurpose
	}{
		{"access_key_id", secrets.PurposeR2AccessKeyID},
		{"secret_access_key", secrets.PurposeR2SecretKey},
	} {
		val, _ := r2Map[pair.field].(string)
		if err := validateSecretBindingOr422(reg, val, pair.purpose, endpoint); err != nil {
			return err
		}
	}
	return nil
}

func validateNodeImageSecretBinding(reg *secrets.Registry, niMap map[string]any) error {
	val, _ := niMap["api_key"].(string)
	return validateSecretBindingOr422(reg, val, secrets.PurposeNodeImageAPIKey, nodeimage.DefaultAPIURL)
}

func validateWebhookSecurity(cfg *config.Config, reg *secrets.Registry, rawWebhook string) error {
	trimmed := strings.TrimSpace(rawWebhook)
	if trimmed == "" {
		return nil
	}
	var resolved string
	if reg != nil && reg.HasSecretID(trimmed) {
		entry, _ := reg.EntryByID(trimmed)
		val, err := reg.ResolveSecretReference(trimmed, secrets.PurposeWebhookURL, entry.Origin, "API key")
		if err != nil {
			return &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
		}
		resolved = val
	} else {
		var err error
		resolved, err = reg.ResolveSecretReference(trimmed, secrets.PurposeWebhookURL, "", "Webhook URL")
		if err != nil {
			return &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
		}
	}
	if strings.TrimSpace(resolved) != "" && len(cfg.WebhookSigningSecret) < 32 {
		return &coreerrors.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "Webhook signing secret must contain at least 32 bytes",
		}
	}
	return nil
}

func maskProxyValue(reg *secrets.Registry, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if reg != nil && reg.HasSecretID(trimmed) {
		return trimmed
	}
	return redaction.MaskSocks5ProxyURL(trimmed)
}

func maskWebhookValue(reg *secrets.Registry, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if reg != nil && reg.HasSecretID(trimmed) {
		return trimmed
	}
	return redaction.MaskWebhookURL(trimmed)
}

func presetProviderCapabilitiesMap(p settingsstore.PresetRecord) map[string]any {
	if apipaths.NormalizeProviderKind(p.ProviderKind) != apipaths.ProviderKindAsyncJSON {
		return provider.DefaultCapabilities().AsMap()
	}
	return provider.ProviderCapabilitiesFromRaw(p.ProviderConfig).AsMap()
}

func storedProviderConfigMap(p settingsstore.PresetRecord) map[string]any {
	if len(p.ProviderConfig) == 0 {
		return nil
	}
	res, err := provider.ResolveProviderConfig(p.ProviderConfig)
	if err != nil {
		return nil
	}
	return res.Snapshot
}

func serializePreset(cfg *config.Config, reg *secrets.Registry, p settingsstore.PresetRecord) settingsschema.ApiPresetResponse {
	view := reg.ClassifySecret(p.APIKey)
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "Untitled preset"
	}
	apiPath := apipaths.NormalizeAPIPath(p.APIPath, cfg)
	defRF := p.DefaultResponseFormat
	return settingsschema.ApiPresetResponse{
		ID:                    p.ID,
		Name:                  name,
		APIURL:                strings.TrimRight(p.APIURL, "/"),
		APIPath:               apiPath,
		DefaultModel:          apipaths.NormalizeDefaultModel(p.DefaultModel, apiPath, cfg),
		DefaultResponseFormat: apipaths.NormalizeDefaultResponseFormat(&defRF),
		SupportsMask:          p.SupportsMask,
		PromptGuard:           p.PromptGuard,
		ProviderKind:          apipaths.NormalizeProviderKind(p.ProviderKind),
		ProviderConfig:        storedProviderConfigMap(p),
		ProviderCapabilities:  presetProviderCapabilitiesMap(p),
		APIKeyMasked:          view.Masked,
		HasAPIKey:             view.Has,
		APIKeySource:          view.Source,
		APIKeyEnvVar:          view.EnvVar,
		APIKeySecretID:        view.SecretID,
	}
}

func (s *Service) buildResponseFromPayload(cfg *config.Config, st *settingsstore.SettingsPayload) settingsschema.SettingsResponse {
	reg, _ := secrets.NewRegistry(cfg, nil)
	active, ok := st.FindPreset(nil)
	if !ok && len(st.Presets) > 0 {
		active = st.Presets[0]
	}
	activeKeyView := reg.ClassifySecret(active.APIKey)
	activePath := apipaths.NormalizeAPIPath(active.APIPath, cfg)
	activeDefRF := active.DefaultResponseFormat

	presetsResp := make([]settingsschema.ApiPresetResponse, 0, len(st.Presets))
	for _, p := range st.Presets {
		presetsResp = append(presetsResp, serializePreset(cfg, reg, p))
	}

	optModel := strings.TrimSpace(st.PromptOptimizer.Model)
	if optModel == "" {
		optModel = cfg.PromptOptimizerModel
	}
	optTimeout := st.PromptOptimizer.TimeoutSeconds
	if optTimeout <= 0 {
		optTimeout = cfg.PromptOptimizerTimeoutSeconds
	}
	optKeyView := reg.ClassifySecret(st.PromptOptimizer.APIKey)
	optResp := settingsschema.PromptOptimizerSettingsResponse{
		Enabled:        st.PromptOptimizer.Enabled,
		APIURL:         strings.TrimSpace(st.PromptOptimizer.APIURL),
		Model:          optModel,
		TimeoutSeconds: optTimeout,
		APIKeyMasked:   optKeyView.Masked,
		HasAPIKey:      optKeyView.Has,
		APIKeySource:   optKeyView.Source,
		APIKeyEnvVar:   optKeyView.EnvVar,
		APIKeySecretID: optKeyView.SecretID,
	}

	assistURL, assistPath := AssistantEndpointFromOptimizerURL(optResp.APIURL)
	visionModel := strings.TrimSpace(st.AIAssistant.VisionModel)
	if visionModel == "" {
		visionModel = optModel
	}
	rounds := st.AIAssistant.AgentMaxToolRounds
	if rounds <= 0 {
		rounds = 4
	}
	assistResp := settingsschema.AIAssistantSettingsResponse{
		Enabled:                 st.AIAssistant.Enabled,
		APIURL:                  assistURL,
		Model:                   optModel,
		VisionModel:             visionModel,
		AgentEnabled:            st.AIAssistant.AgentEnabled,
		AgentModel:              strings.TrimSpace(st.AIAssistant.AgentModel),
		AgentMaxToolRounds:      rounds,
		AgentSystemPrompt:       st.AIAssistant.AgentSystemPrompt,
		AgentWebSearchEnabled:   st.AIAssistant.AgentWebSearchEnabled,
		AgentWebSearchSupported: st.AIAssistant.AgentWebSearchSupp,
		TimeoutSeconds:          optTimeout,
		APIPath:                 assistPath,
		APIKeyMasked:            optKeyView.Masked,
		HasAPIKey:               optKeyView.Has,
		APIKeySource:            optKeyView.Source,
		APIKeyEnvVar:            optKeyView.EnvVar,
		APIKeySecretID:          optKeyView.SecretID,
	}

	r2AK, _ := st.R2Backup["access_key_id"].(string)
	r2SK, _ := st.R2Backup["secret_access_key"].(string)
	r2AKView := reg.ClassifySecret(r2AK)
	r2SKView := reg.ClassifySecret(r2SK)
	r2Enabled, _ := st.R2Backup["enabled"].(bool)
	r2Endpoint, _ := st.R2Backup["endpoint_url"].(string)
	r2Bucket, _ := st.R2Backup["bucket_name"].(string)
	r2Region, _ := st.R2Backup["region"].(string)
	if strings.TrimSpace(r2Region) == "" {
		r2Region = "auto"
	}
	r2Prefix, _ := st.R2Backup["key_prefix"].(string)
	r2Interval := 0
	if iv, ok := st.R2Backup["sync_interval_hours"].(int); ok && iv >= 0 {
		r2Interval = iv
	}
	r2Resp := settingsschema.R2BackupSettingsResponse{
		Enabled:                 r2Enabled,
		EndpointURL:             strings.TrimSpace(r2Endpoint),
		BucketName:              strings.TrimSpace(r2Bucket),
		Region:                  strings.TrimSpace(r2Region),
		KeyPrefix:               strings.TrimSpace(r2Prefix),
		SyncIntervalHours:       r2Interval,
		AccessKeyIDMasked:       r2AKView.Masked,
		HasAccessKeyID:          r2AKView.Has,
		AccessKeyIDSource:       r2AKView.Source,
		AccessKeyIDEnvVar:       r2AKView.EnvVar,
		AccessKeyIDSecretID:     r2AKView.SecretID,
		SecretAccessKeyMasked:   r2SKView.Masked,
		HasSecretAccessKey:      r2SKView.Has,
		SecretAccessKeySource:   r2SKView.Source,
		SecretAccessKeyEnvVar:   r2SKView.EnvVar,
		SecretAccessKeySecretID: r2SKView.SecretID,
	}

	niEnabled, _ := st.NodeImage["enabled"].(bool)
	niKey, _ := st.NodeImage["api_key"].(string)
	niKeyView := reg.ClassifySecret(niKey)
	_, niErr := nodeimage.ResolveSettings(cfg, st.NodeImage, false)
	niResp := settingsschema.NodeImageSettingsResponse{
		Enabled:          niEnabled,
		APIKeyMasked:     niKeyView.Masked,
		HasAPIKey:        niKeyView.Has,
		APIKeyResolvable: niErr == nil,
		APIKeySource:     niKeyView.Source,
		APIKeyEnvVar:     niKeyView.EnvVar,
		APIKeySecretID:   niKeyView.SecretID,
	}

	return settingsschema.SettingsResponse{
		ActivePresetID:            active.ID,
		APIURL:                    strings.TrimRight(active.APIURL, "/"),
		APIKeyMasked:              activeKeyView.Masked,
		HasAPIKey:                 activeKeyView.Has,
		APIKeySource:              activeKeyView.Source,
		APIKeyEnvVar:              activeKeyView.EnvVar,
		APIKeySecretID:            activeKeyView.SecretID,
		APIPath:                   activePath,
		DefaultModel:              apipaths.NormalizeDefaultModel(active.DefaultModel, activePath, cfg),
		DefaultResponseFormat:     apipaths.NormalizeDefaultResponseFormat(&activeDefRF),
		SupportsMask:              active.SupportsMask,
		PromptGuard:               active.PromptGuard,
		ProviderKind:              apipaths.NormalizeProviderKind(active.ProviderKind),
		ProviderCapabilities:      presetProviderCapabilitiesMap(active),
		HasUpstreamSocks5Proxy:    strings.TrimSpace(st.UpstreamSocks5Proxy) != "",
		UpstreamSocks5ProxyMasked: maskProxyValue(reg, st.UpstreamSocks5Proxy),
		HasWebhookURL:             strings.TrimSpace(st.WebhookURL) != "",
		WebhookURLMasked:          maskWebhookValue(reg, st.WebhookURL),
		Presets:                   presetsResp,
		PromptOptimizer:           optResp,
		AIAssistant:               assistResp,
		R2Backup:                  r2Resp,
		NodeImage:                 niResp,
		ImageUploadLimits: settingsschema.ImageUploadLimitsResponse{
			MaxFileSizeBytes: int64(cfg.MaxFileSizeMB) * 1024 * 1024,
			MaxImagePixels:   cfg.MaxImagePixels,
		},
	}
}

// GetSettings loads current settings and builds SettingsResponse.
func (s *Service) GetSettings(ctx context.Context) (settingsschema.SettingsResponse, error) {
	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	return s.buildResponseFromPayload(s.cfgStore.Load(), st), nil
}

func applyPresetProvider(preset *settingsstore.PresetRecord, providerKind *string, providerConfig map[string]any) error {
	if providerKind != nil {
		preset.ProviderKind = apipaths.NormalizeProviderKind(*providerKind)
	}
	if providerConfig != nil {
		preset.ProviderConfig = providerConfig
	}
	if apipaths.NormalizeProviderKind(preset.ProviderKind) == apipaths.ProviderKindAsyncJSON {
		if len(preset.ProviderConfig) == 0 {
			return &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "provider_config is required when provider_kind is async_json",
			}
		}
		caps := provider.ProviderCapabilitiesFromRaw(preset.ProviderConfig)
		preset.Capabilities = caps
		preset.SupportsMask = caps.Mask
	}
	return nil
}

func applyPromptOptimizerUpdates(cfg *config.Config, cur settingsstore.PromptOptimizerSettings, req *settingsschema.PromptOptimizerSettingsRequest) settingsstore.PromptOptimizerSettings {
	out := cur
	if req == nil {
		return out
	}
	if req.Enabled != nil {
		out.Enabled = *req.Enabled
	}
	if req.APIURL != nil {
		nextURL := strings.TrimSpace(*req.APIURL)
		if out.APIKey != "" && !secrets.SameOrigin(out.APIURL, nextURL) {
			out.APIKey = ""
		}
		out.APIURL = nextURL
	}
	if req.Model != nil {
		out.Model = strings.TrimSpace(*req.Model)
	}
	if req.TimeoutSeconds != nil {
		out.TimeoutSeconds = *req.TimeoutSeconds
	}
	if req.APIKey != nil {
		k := strings.TrimSpace(*req.APIKey)
		if k != "" && k != settingsschema.MaskedSecretValue {
			out.APIKey = k
		} else if k == "" {
			out.APIKey = ""
		}
	}
	if out.Model == "" {
		out.Model = cfg.PromptOptimizerModel
	}
	if out.TimeoutSeconds <= 0 {
		out.TimeoutSeconds = cfg.PromptOptimizerTimeoutSeconds
	}
	return out
}

func applyAIAssistantUpdates(cur settingsstore.AIAssistantSettings, req *settingsschema.AIAssistantSettingsRequest) settingsstore.AIAssistantSettings {
	out := cur
	if req == nil {
		return out
	}
	if req.Enabled != nil {
		out.Enabled = *req.Enabled
	}
	if req.VisionModel != nil {
		out.VisionModel = strings.TrimSpace(*req.VisionModel)
	}
	if req.AgentEnabled != nil {
		out.AgentEnabled = *req.AgentEnabled
	}
	if req.AgentModel != nil {
		out.AgentModel = strings.TrimSpace(*req.AgentModel)
	}
	if req.AgentMaxToolRounds != nil {
		out.AgentMaxToolRounds = *req.AgentMaxToolRounds
	}
	if req.AgentSystemPrompt != nil {
		out.AgentSystemPrompt = strings.TrimSpace(*req.AgentSystemPrompt)
	}
	if req.AgentWebSearchEnabled != nil {
		out.AgentWebSearchEnabled = *req.AgentWebSearchEnabled
	}
	if req.AgentWebSearchSupported != nil {
		out.AgentWebSearchSupp = *req.AgentWebSearchSupported
	}
	return out
}

func applyR2Updates(cur map[string]any, req *settingsschema.R2BackupSettingsRequest) map[string]any {
	out := make(map[string]any, len(cur)+8)
	for k, v := range cur {
		out[k] = v
	}
	if req == nil {
		return out
	}
	if req.Enabled != nil {
		out["enabled"] = *req.Enabled
	}
	if req.EndpointURL != nil {
		nextEndpoint := strings.TrimSpace(*req.EndpointURL)
		curEndpoint, _ := out["endpoint_url"].(string)
		ak, _ := out["access_key_id"].(string)
		sk, _ := out["secret_access_key"].(string)
		if (ak != "" || sk != "") && !secrets.SameOrigin(curEndpoint, nextEndpoint) {
			out["access_key_id"] = ""
			out["secret_access_key"] = ""
		}
		out["endpoint_url"] = nextEndpoint
	}
	if req.BucketName != nil {
		out["bucket_name"] = strings.TrimSpace(*req.BucketName)
	}
	if req.Region != nil {
		r := strings.TrimSpace(*req.Region)
		if r == "" {
			r = "auto"
		}
		out["region"] = r
	}
	if req.KeyPrefix != nil {
		out["key_prefix"] = strings.TrimSpace(*req.KeyPrefix)
	}
	if req.SyncIntervalHours != nil {
		out["sync_interval_hours"] = *req.SyncIntervalHours
	}
	for _, pair := range []struct {
		key string
		val *string
	}{
		{"access_key_id", req.AccessKeyID},
		{"secret_access_key", req.SecretAccessKey},
	} {
		if pair.val == nil {
			continue
		}
		k := strings.TrimSpace(*pair.val)
		if k != "" && k != settingsschema.MaskedSecretValue {
			out[pair.key] = k
		} else if k == "" {
			out[pair.key] = ""
		}
	}
	return out
}

func applyNodeImageUpdates(cur map[string]any, req *settingsschema.NodeImageSettingsRequest) map[string]any {
	out := make(map[string]any, len(cur)+2)
	for k, v := range cur {
		out[k] = v
	}
	if req == nil {
		return out
	}
	if req.Enabled != nil {
		out["enabled"] = *req.Enabled
	}
	if req.APIKey != nil {
		k := strings.TrimSpace(*req.APIKey)
		if k != "" && k != settingsschema.MaskedSecretValue {
			out["api_key"] = k
		} else if k == "" {
			out["api_key"] = ""
		}
	}
	return out
}

// UpdateSettings validates all groups atomically before persisting any change.
func (s *Service) UpdateSettings(ctx context.Context, req *settingsschema.SettingsRequest) (settingsschema.SettingsResponse, error) {
	done := s.writeGuard.Begin()
	defer done()

	cfg := s.cfgStore.Load()
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}

	targetIdx := -1
	if req.ActivePresetID != nil && strings.TrimSpace(*req.ActivePresetID) != "" {
		want := strings.TrimSpace(*req.ActivePresetID)
		for i, p := range st.Presets {
			if p.ID == want {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 {
			return settingsschema.SettingsResponse{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Preset not found"}
		}
	} else {
		for i, p := range st.Presets {
			if p.ID == st.ActivePresetID {
				targetIdx = i
				break
			}
		}
		if targetIdx < 0 && len(st.Presets) > 0 {
			targetIdx = 0
		}
	}
	if targetIdx < 0 {
		return settingsschema.SettingsResponse{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Preset not found"}
	}

	draft := st.Presets[targetIdx]
	if req.PresetName != nil {
		if n := strings.TrimSpace(*req.PresetName); n != "" {
			draft.Name = n
		}
	}
	if strings.TrimSpace(draft.Name) == "" {
		draft.Name = "Untitled preset"
	}
	prevURL := draft.APIURL
	nextURL := strings.TrimRight(req.APIURL, "/")
	if draft.APIKey != "" && !secrets.SameOrigin(prevURL, nextURL) {
		draft.APIKey = ""
	}
	draft.APIURL = nextURL
	if req.APIKey != nil {
		draft.APIKey = strings.TrimSpace(*req.APIKey)
	}
	draft.APIPath = apipaths.NormalizeAPIPath(req.APIPath, cfg)
	if req.DefaultModel != nil {
		draft.DefaultModel = apipaths.NormalizeDefaultModel(*req.DefaultModel, draft.APIPath, cfg)
	}
	if req.DefaultResponseFormat != nil {
		draft.DefaultResponseFormat = apipaths.NormalizeDefaultResponseFormat(req.DefaultResponseFormat)
	}
	if req.SupportsMask != nil {
		draft.SupportsMask = *req.SupportsMask
	}
	if req.PromptGuard != nil {
		draft.PromptGuard = *req.PromptGuard
	}
	if err := applyPresetProvider(&draft, req.ProviderKind, req.ProviderConfig); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	if err := validatePresetSecretBinding(reg, draft); err != nil {
		return settingsschema.SettingsResponse{}, err
	}

	nextProxy := st.UpstreamSocks5Proxy
	if req.UpstreamSocks5Proxy != nil {
		requested := strings.TrimSpace(*req.UpstreamSocks5Proxy)
		if !(st.UpstreamSocks5Proxy != "" && requested == maskProxyValue(reg, st.UpstreamSocks5Proxy)) {
			nextProxy = requested
		}
	}

	nextWebhook := st.WebhookURL
	if req.WebhookURL != nil {
		requested := strings.TrimSpace(*req.WebhookURL)
		if !(st.WebhookURL != "" && requested == maskWebhookValue(reg, st.WebhookURL)) {
			nextWebhook = requested
		}
		if err := validateWebhookSecurity(cfg, reg, nextWebhook); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
	}

	var updatedOptimizer *settingsstore.PromptOptimizerSettings
	if req.PromptOptimizer != nil {
		opt := applyPromptOptimizerUpdates(cfg, st.PromptOptimizer, req.PromptOptimizer)
		if err := validateOptimizerSecretBinding(reg, opt); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
		updatedOptimizer = &opt
	}

	var updatedAssistant *settingsstore.AIAssistantSettings
	if req.AIAssistant != nil {
		assist := applyAIAssistantUpdates(st.AIAssistant, req.AIAssistant)
		updatedAssistant = &assist
	}

	var updatedR2 map[string]any
	if req.R2Backup != nil {
		r2Map := applyR2Updates(st.R2Backup, req.R2Backup)
		if ep, _ := r2Map["endpoint_url"].(string); ep != "" {
			if err := validators.ValidateR2EndpointURL(ctx, ep, true, s.lookupIPs); err != nil {
				return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
					Status: http.StatusUnprocessableEntity,
					Detail: err.Error(),
					Err:    err,
				}
			}
		}
		if err := validateR2SecretBindings(reg, r2Map); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
		updatedR2 = r2Map
	}

	var updatedNodeImage map[string]any
	if req.NodeImage != nil {
		niMap := applyNodeImageUpdates(st.NodeImage, req.NodeImage)
		if err := validateNodeImageSecretBinding(reg, niMap); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
		updatedNodeImage = niMap
	}

	st.Presets[targetIdx] = draft
	st.ActivePresetID = draft.ID
	st.UpstreamSocks5Proxy = nextProxy
	st.WebhookURL = nextWebhook
	if err := s.store.ReplaceSettings(ctx, st, s.now()); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	if updatedOptimizer != nil {
		if err := s.store.SavePromptOptimizerSettings(ctx, *updatedOptimizer); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
	}
	if updatedAssistant != nil {
		if err := s.store.SaveAIAssistantSettings(ctx, *updatedAssistant); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
	}
	if updatedR2 != nil {
		if err := s.store.SaveR2BackupSettings(ctx, updatedR2); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
	}
	if updatedNodeImage != nil {
		if err := s.store.SaveNodeImageSettings(ctx, updatedNodeImage); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
	}

	return s.GetSettings(ctx)
}
