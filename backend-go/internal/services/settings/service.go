package settings

import (
	"context"
	"net/http"
	"strconv"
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
	"sync"
)

// Service implements Settings, Presets, Provider Mapping, R2 Health, and Overall Config business logic.
type Service struct {
	cfgStore        *config.Store
	db              *db.DB
	store           *settingsstore.Store
	pool            *httpx.ClientPool
	writeGuard      settingsstore.WriteGuard
	nowFn           func() time.Time
	lookupIPs       func(context.Context, string) ([]string, error)
	s3ClientFactory func(r2.EffectiveSettings, int) r2.S3Client
	reloader        *db.OverallConfigReloader

	// r2ClientMu guards r2Clients: R2 health probes reuse one S3 client per
	// effective settings instead of rebuilding a Transport (fresh TLS state)
	// on every probe.
	r2ClientMu sync.Mutex
	r2Clients  map[string]r2.S3Client
}

// r2HealthClient returns a cached S3 client for the resolved settings so
// repeated probes reuse the same pooled TLS connections.
func (s *Service) r2HealthClient(eff r2.EffectiveSettings, concurrency int) r2.S3Client {
	key := eff.EndpointURL + "\x00" + eff.BucketName + "\x00" + eff.Region + "\x00" + eff.AccessKeyID + "\x00" + eff.SecretAccessKey + "\x00" + strconv.Itoa(concurrency)
	s.r2ClientMu.Lock()
	if c, ok := s.r2Clients[key]; ok {
		s.r2ClientMu.Unlock()
		return c
	}
	s.r2ClientMu.Unlock()
	c := r2.NewHTTPS3Client(eff, concurrency, nil)
	s.r2ClientMu.Lock()
	if s.r2Clients == nil {
		s.r2Clients = make(map[string]r2.S3Client)
	}
	// Bounded: keep at most a handful of settings variants alive.
	if len(s.r2Clients) >= 8 {
		clear(s.r2Clients)
	}
	s.r2Clients[key] = c
	s.r2ClientMu.Unlock()
	return c
}

// Option customizes Service construction.
type Option func(*Service)

// WithClientPool injects a shared httpx.ClientPool.
func WithClientPool(pool *httpx.ClientPool) Option {
	return func(s *Service) { s.pool = pool }
}

// WithLookupIPs injects a custom DNS resolver (for tests).
func WithLookupIPs(fn func(context.Context, string) ([]string, error)) Option {
	return func(s *Service) { s.lookupIPs = fn }
}

// WithConfigReloader attaches the shared OverallConfigReloader invoked after PUT /api/settings/overall-config.
func WithConfigReloader(r *db.OverallConfigReloader) Option {
	return func(s *Service) { s.reloader = r }
}

// NewService constructs a settings Service.
func NewService(cfgStore *config.Store, database *db.DB, store *settingsstore.Store, opts ...Option) *Service {
	var pool *httpx.ClientPool
	if cfgStore != nil {
		pool = httpx.NewClientPool(nil, httpx.WithConfigStore(cfgStore))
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

func validateR2SecretBindings(reg *secrets.Registry, r2Cfg settingsschema.R2BackupSettings) error {
	for _, pair := range []struct {
		val     string
		purpose secrets.SecretPurpose
	}{
		{r2Cfg.AccessKeyID, secrets.PurposeR2AccessKeyID},
		{r2Cfg.SecretAccessKey, secrets.PurposeR2SecretKey},
	} {
		if err := validateSecretBindingOr422(reg, pair.val, pair.purpose, r2Cfg.EndpointURL); err != nil {
			return err
		}
	}
	return nil
}

func validateNodeImageSecretBinding(reg *secrets.Registry, niCfg settingsschema.NodeImageSettings) error {
	return validateSecretBindingOr422(reg, niCfg.APIKey, secrets.PurposeNodeImageAPIKey, nodeimage.DefaultAPIURL)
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

	r2AKView := reg.ClassifySecret(st.R2Backup.AccessKeyID)
	r2SKView := reg.ClassifySecret(st.R2Backup.SecretAccessKey)
	r2Region := strings.TrimSpace(st.R2Backup.Region)
	if r2Region == "" {
		r2Region = "auto"
	}
	r2Resp := settingsschema.R2BackupSettingsResponse{
		Enabled:                 st.R2Backup.Enabled,
		EndpointURL:             strings.TrimSpace(st.R2Backup.EndpointURL),
		BucketName:              strings.TrimSpace(st.R2Backup.BucketName),
		Region:                  r2Region,
		KeyPrefix:               strings.TrimSpace(st.R2Backup.KeyPrefix),
		SyncIntervalHours:       max(0, st.R2Backup.SyncIntervalHours),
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

	niKeyView := reg.ClassifySecret(st.NodeImage.APIKey)
	_, niErr := nodeimage.ResolveSettings(cfg, st.NodeImage, false)
	niResp := settingsschema.NodeImageSettingsResponse{
		Enabled:          st.NodeImage.Enabled,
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

func applyR2Updates(cur settingsschema.R2BackupSettings, req *settingsschema.R2BackupSettingsRequest) settingsschema.R2BackupSettings {
	out := cur
	if req == nil {
		return out
	}
	if req.Enabled != nil {
		out.Enabled = *req.Enabled
	}
	if req.EndpointURL != nil {
		nextEndpoint := strings.TrimSpace(*req.EndpointURL)
		if (out.AccessKeyID != "" || out.SecretAccessKey != "") && !secrets.SameOrigin(out.EndpointURL, nextEndpoint) {
			out.AccessKeyID = ""
			out.SecretAccessKey = ""
		}
		out.EndpointURL = nextEndpoint
	}
	if req.BucketName != nil {
		out.BucketName = strings.TrimSpace(*req.BucketName)
	}
	if req.Region != nil {
		r := strings.TrimSpace(*req.Region)
		if r == "" {
			r = "auto"
		}
		out.Region = r
	}
	if req.KeyPrefix != nil {
		out.KeyPrefix = strings.TrimSpace(*req.KeyPrefix)
	}
	if req.SyncIntervalHours != nil {
		out.SyncIntervalHours = *req.SyncIntervalHours
	}
	for _, pair := range []struct {
		dst *string
		val *string
	}{
		{&out.AccessKeyID, req.AccessKeyID},
		{&out.SecretAccessKey, req.SecretAccessKey},
	} {
		if pair.val == nil {
			continue
		}
		k := strings.TrimSpace(*pair.val)
		if k != "" && k != settingsschema.MaskedSecretValue {
			*pair.dst = k
		} else if k == "" {
			*pair.dst = ""
		}
	}
	return out
}

func applyNodeImageUpdates(cur settingsschema.NodeImageSettings, req *settingsschema.NodeImageSettingsRequest) settingsschema.NodeImageSettings {
	out := cur
	if req == nil {
		return out
	}
	if req.Enabled != nil {
		out.Enabled = *req.Enabled
	}
	if req.APIKey != nil {
		k := strings.TrimSpace(*req.APIKey)
		if k != "" && k != settingsschema.MaskedSecretValue {
			out.APIKey = k
		} else if k == "" {
			out.APIKey = ""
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

	var updatedR2 *settingsschema.R2BackupSettings
	if req.R2Backup != nil {
		r2Cfg := applyR2Updates(st.R2Backup, req.R2Backup)
		if r2Cfg.EndpointURL != "" {
			if err := validators.ValidateR2EndpointURL(ctx, r2Cfg.EndpointURL, true, s.lookupIPs); err != nil {
				return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
					Status: http.StatusUnprocessableEntity,
					Detail: err.Error(),
					Err:    err,
				}
			}
		}
		if err := validateR2SecretBindings(reg, r2Cfg); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
		updatedR2 = &r2Cfg
	}

	var updatedNodeImage *settingsschema.NodeImageSettings
	if req.NodeImage != nil {
		niCfg := applyNodeImageUpdates(st.NodeImage, req.NodeImage)
		if err := validateNodeImageSecretBinding(reg, niCfg); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
		updatedNodeImage = &niCfg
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
		if err := s.store.SaveR2BackupSettings(ctx, *updatedR2); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
	}
	if updatedNodeImage != nil {
		if err := s.store.SaveNodeImageSettings(ctx, *updatedNodeImage); err != nil {
			return settingsschema.SettingsResponse{}, err
		}
	}

	return s.GetSettings(ctx)
}
