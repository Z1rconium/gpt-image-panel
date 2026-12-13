package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const (
	ActivePresetKey            = "active_preset_id"
	UpstreamSocks5ProxyKey     = "upstream_socks5_proxy"
	WebhookURLKey              = "webhook_url"
	PromptOptimizerSettingsKey = "prompt_optimizer_settings"
	AIAssistantSettingsKey     = "ai_assistant_settings"
)

// PresetRecord represents a normalized row from api_presets.
type PresetRecord struct {
	ID                    string                        `json:"id"`
	Name                  string                        `json:"name"`
	APIURL                string                        `json:"api_url"`
	APIKey                string                        `json:"api_key"`
	APIPath               string                        `json:"api_path"`
	DefaultModel          string                        `json:"default_model"`
	DefaultResponseFormat string                        `json:"default_response_format"`
	SupportsMask          bool                          `json:"supports_mask"`
	PromptGuard           bool                          `json:"prompt_guard"`
	ProviderKind          string                        `json:"provider_kind"`
	ProviderConfig        map[string]any                `json:"provider_config"`
	Capabilities          provider.ProviderCapabilities `json:"capabilities"`
}

// ExecutablePreset holds a preset paired with its normalized endpoint URL and resolved secrets.
type ExecutablePreset struct {
	Preset   PresetRecord
	APIURL   string
	APIKey   string
	ProxyURL string
}

// PresetResolveOptions configures preset URL/secret resolution strictness per caller.
type PresetResolveOptions struct {
	APIKeyLabel    string
	APIURLRequired bool
	APIKeyRequired bool
	IncludeProxy   bool
	ProxyLabel     string
}

var (
	// ErrPresetAPIURLMissing indicates the preset has no configured API URL.
	ErrPresetAPIURLMissing = errors.New("API URL not configured")
	// ErrPresetAPIKeyMissing indicates a required preset API key resolved empty.
	ErrPresetAPIKeyMissing = errors.New("API key not configured")
)

// ResolveExecutablePreset normalizes a preset's base URL and resolves its API key and optional SOCKS5 proxy secret.
func ResolveExecutablePreset(cfg *config.Config, preset PresetRecord, socks5Proxy string, opts PresetResolveOptions) (ExecutablePreset, error) {
	rawURL := strings.TrimRight(strings.TrimSpace(preset.APIURL), "/")
	if rawURL == "" && opts.APIURLRequired {
		return ExecutablePreset{}, ErrPresetAPIURLMissing
	}
	normURL := ""
	if rawURL != "" {
		var err error
		normURL, err = validators.NormalizeUpstreamBaseURL(rawURL)
		if err != nil {
			return ExecutablePreset{}, err
		}
	}

	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return ExecutablePreset{}, err
	}
	keyLabel := strings.TrimSpace(opts.APIKeyLabel)
	if keyLabel == "" {
		keyLabel = "API key"
	}
	resolvedKey, err := reg.ResolveSecretReference(preset.APIKey, secrets.PurposeUpstreamAPI, normURL, keyLabel)
	if err != nil {
		return ExecutablePreset{}, err
	}
	if opts.APIKeyRequired && strings.TrimSpace(resolvedKey) == "" {
		return ExecutablePreset{}, ErrPresetAPIKeyMissing
	}

	resolvedProxy := ""
	if opts.IncludeProxy && strings.TrimSpace(socks5Proxy) != "" {
		proxyLabel := strings.TrimSpace(opts.ProxyLabel)
		if proxyLabel == "" {
			proxyLabel = "SOCKS5 proxy"
		}
		p, perr := reg.ResolveSecretReference(socks5Proxy, secrets.PurposeUpstreamProxy, "", proxyLabel)
		if perr != nil {
			return ExecutablePreset{}, perr
		}
		resolvedProxy = strings.TrimSpace(p)
	}

	return ExecutablePreset{
		Preset:   preset,
		APIURL:   normURL,
		APIKey:   resolvedKey,
		ProxyURL: resolvedProxy,
	}, nil
}

// PromptOptimizerSettings mirrors backend/app/core/settings_defaults.py prompt optimizer config.
type PromptOptimizerSettings struct {
	Enabled        bool   `json:"enabled"`
	APIURL         string `json:"api_url"`
	APIKey         string `json:"api_key"`
	Model          string `json:"model"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// AIAssistantSettings mirrors backend/app/core/settings_defaults.py ai assistant config.
type AIAssistantSettings struct {
	Enabled               bool   `json:"enabled"`
	VisionModel           string `json:"vision_model"`
	AgentEnabled          bool   `json:"agent_enabled"`
	AgentModel            string `json:"agent_model"`
	AgentMaxToolRounds    int    `json:"agent_max_tool_rounds"`
	AgentSystemPrompt     string `json:"agent_system_prompt"`
	AgentWebSearchEnabled bool   `json:"agent_web_search_enabled"`
	AgentWebSearchSupp    bool   `json:"agent_web_search_supported"`
}

// SettingsPayload mirrors the persisted settings payload loaded by Python repositories.
type SettingsPayload struct {
	ActivePresetID      string                           `json:"active_preset_id"`
	UpstreamSocks5Proxy string                           `json:"upstream_socks5_proxy"`
	WebhookURL          string                           `json:"webhook_url"`
	Presets             []PresetRecord                   `json:"presets"`
	PromptOptimizer     PromptOptimizerSettings          `json:"prompt_optimizer"`
	AIAssistant         AIAssistantSettings              `json:"ai_assistant"`
	R2Backup            settingsschema.R2BackupSettings  `json:"r2_backup"`
	NodeImage           settingsschema.NodeImageSettings `json:"nodeimage"`
}

// SetSettingValue writes or updates one raw key/value pair in settings_kv.
func (s *Store) SetSettingValue(ctx context.Context, key, value string) error {
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO settings_kv (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, value,
		)
		return err
	}, db.WithMetricName("write_setting_kv"))
	if err == nil {
		s.InvalidateCachedSettings()
	}
	return err
}

func normalizeStoredSecret(reg *secrets.Registry, rawVal, fieldName string, normalizer func(string) (string, error)) string {
	trimmed := strings.TrimSpace(rawVal)
	if trimmed == "" {
		return ""
	}
	if _, ok := secrets.GetEnvVarRefName(trimmed); ok {
		return trimmed
	}
	if reg != nil {
		if norm, err := reg.NormalizeSecretEnvRefOrPlaintext(trimmed, fieldName, normalizer); err == nil {
			return norm
		}
	}
	if normalizer != nil {
		if norm, err := normalizer(trimmed); err == nil {
			return norm
		}
	}
	return trimmed
}

func defaultSecretRef(reg *secrets.Registry, secretID, rawVal string) string {
	if reg != nil && reg.HasSecretID(secretID) {
		return secretID
	}
	if envName, ok := secrets.GetEnvVarRefName(rawVal); ok {
		return "${" + envName + "}"
	}
	return ""
}

func defaultPromptOptimizerSettings(cfg *config.Config, reg *secrets.Registry) PromptOptimizerSettings {
	model := ""
	timeoutSec := 60
	enabled := false
	apiURL := ""
	apiKeyRaw := ""
	if cfg != nil {
		enabled = cfg.PromptOptimizerEnabled
		apiURL = cfg.PromptOptimizerAPIURL
		apiKeyRaw = cfg.PromptOptimizerAPIKey
		model = cfg.PromptOptimizerModel
		if cfg.PromptOptimizerTimeoutSeconds > 0 {
			timeoutSec = cfg.PromptOptimizerTimeoutSeconds
		}
	}
	return PromptOptimizerSettings{
		Enabled:        enabled,
		APIURL:         apiURL,
		APIKey:         defaultSecretRef(reg, "builtin-prompt-optimizer-key", apiKeyRaw),
		Model:          model,
		TimeoutSeconds: timeoutSec,
	}
}

func normalizePromptOptimizerSettings(cfg *config.Config, reg *secrets.Registry, raw map[string]any) PromptOptimizerSettings {
	def := defaultPromptOptimizerSettings(cfg, reg)
	if raw == nil {
		return def
	}
	model := strFromMap(raw, "model")
	if model == "" {
		model = def.Model
	}
	timeout := def.TimeoutSeconds
	if tc := coerceNonNegInt(raw["timeout_seconds"], def.TimeoutSeconds); tc > 0 {
		timeout = tc
	}
	return PromptOptimizerSettings{
		Enabled:        coerceBool(raw["enabled"], def.Enabled),
		APIURL:         strFromMap(raw, "api_url"),
		APIKey:         strFromMap(raw, "api_key"),
		Model:          model,
		TimeoutSeconds: timeout,
	}
}

func defaultAIAssistantSettings(cfg *config.Config) AIAssistantSettings {
	var enabled bool
	var visionModel string
	if cfg != nil {
		enabled = cfg.AIAssistantEnabled
		visionModel = strings.TrimSpace(cfg.AIAssistantVisionModel)
		if visionModel == "" {
			visionModel = cfg.PromptOptimizerModel
		}
	}
	return AIAssistantSettings{
		Enabled:            enabled,
		VisionModel:        visionModel,
		AgentMaxToolRounds: 4,
	}
}

func normalizeAIAssistantSettings(cfg *config.Config, raw map[string]any) AIAssistantSettings {
	def := defaultAIAssistantSettings(cfg)
	if raw == nil {
		return def
	}
	visionModel := strFromMap(raw, "vision_model")
	if visionModel == "" {
		visionModel = def.VisionModel
	}
	if visionModel == "" && cfg != nil {
		visionModel = cfg.PromptOptimizerModel
	}
	ceiling := 10
	if cfg != nil && cfg.AgentMaxToolRoundsCeiling > 0 {
		ceiling = cfg.AgentMaxToolRoundsCeiling
	}
	rounds := coerceNonNegInt(raw["agent_max_tool_rounds"], def.AgentMaxToolRounds)
	if rounds < 1 {
		rounds = def.AgentMaxToolRounds
	}
	if rounds > ceiling {
		rounds = ceiling
	}
	agentModel := strFromMap(raw, "agent_model")
	if len([]rune(agentModel)) > 200 {
		agentModel = string([]rune(agentModel)[:200])
	}
	agentSysPrompt := strFromMap(raw, "agent_system_prompt")
	if len([]rune(agentSysPrompt)) > 4000 {
		agentSysPrompt = string([]rune(agentSysPrompt)[:4000])
	}
	return AIAssistantSettings{
		Enabled:               coerceBool(raw["enabled"], def.Enabled),
		VisionModel:           visionModel,
		AgentEnabled:          coerceBool(raw["agent_enabled"], def.AgentEnabled),
		AgentModel:            agentModel,
		AgentMaxToolRounds:    rounds,
		AgentSystemPrompt:     agentSysPrompt,
		AgentWebSearchEnabled: coerceBool(raw["agent_web_search_enabled"], false),
		AgentWebSearchSupp:    coerceBool(raw["agent_web_search_supported"], false),
	}
}

func normalizePresetRecord(cfg *config.Config, raw PresetRecord) PresetRecord {
	raw.ID = strings.TrimSpace(raw.ID)
	raw.Name = strings.TrimSpace(raw.Name)
	raw.APIURL = strings.TrimRight(strings.TrimSpace(raw.APIURL), "/")
	raw.APIKey = strings.TrimSpace(raw.APIKey)
	raw.ProviderKind = apipaths.NormalizeProviderKind(raw.ProviderKind)
	raw.APIPath = apipaths.NormalizeAPIPath(raw.APIPath, cfg)
	raw.DefaultModel = apipaths.NormalizeDefaultModel(raw.DefaultModel, raw.APIPath, cfg)
	if raw.ProviderKind == apipaths.ProviderKindAsyncJSON && raw.ProviderConfig != nil {
		caps := provider.ProviderCapabilitiesFromRaw(raw.ProviderConfig)
		raw.Capabilities = caps
		raw.SupportsMask = caps.Mask
		raw.DefaultResponseFormat = ""
	} else {
		raw.Capabilities = provider.DefaultCapabilities()
		rf := raw.DefaultResponseFormat
		raw.DefaultResponseFormat = apipaths.NormalizeDefaultResponseFormat(&rf)
	}
	return raw
}

// LoadSettings reads settings_kv and api_presets (falling back to Config defaults if api_presets is empty).
// Results are cached in-process: concurrent callers share a single DB load via singleflight, every
// successful settings write or config swap invalidates the cache, and cache hits are re-verified
// against the persisted settings version (bumped transactionally by triggers on settings_kv/api_presets)
// at most once per poll interval, so cross-instance writes converge within roughly that bound. The
// returned payload is a private deep copy, so callers may freely mutate it without corrupting the
// shared cache.
func (s *Store) LoadSettings(ctx context.Context) (*SettingsPayload, error) {
	return s.loadSettings(ctx, false)
}

// LoadSettingsVerified behaves like LoadSettings but re-checks the persisted
// settings version on every call. Credential and proxy consumers must use it so
// a settings change committed by another instance is observed before new
// upstream work starts; if the version check itself fails, it fails closed
// instead of serving the cached payload.
func (s *Store) LoadSettingsVerified(ctx context.Context) (*SettingsPayload, error) {
	return s.loadSettings(ctx, true)
}

func (s *Store) loadSettings(ctx context.Context, critical bool) (*SettingsPayload, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg := s.cfgStore.Load()

	if cached := s.currentCached(cfg); cached != nil {
		due := critical || time.Since(s.lastVerified()) >= s.pollInterval
		if !due {
			return cached.payload.Clone(), nil
		}
		ver, err := s.readSettingsVersion(ctx, critical)
		if err != nil {
			// The version check failed, so the cache age is unknown. Never
			// serve unbounded stale data: critical consumers (credentials,
			// proxy) fail closed, ordinary consumers may keep serving the
			// cached payload only while it is still inside the stale-serve
			// window measured from the last successful verification.
			if critical || time.Since(s.lastVerified()) > s.staleServeWindow {
				return nil, fmt.Errorf("settings version check failed: %w", err)
			}
			return cached.payload.Clone(), nil
		}
		if ver == cached.version {
			s.cacheMu.Lock()
			if s.cached == cached {
				s.verifiedAt = time.Now()
			}
			s.cacheMu.Unlock()
			return cached.payload.Clone(), nil
		}
		// Persisted settings moved: drop the affected cache entries so the
		// singleflight reload below observes the write.
		s.InvalidateCachedSettings()
	}

	ch := s.loadSF.DoChan("load-settings", func() (any, error) {
		s.cacheMu.Lock()
		gen := s.cacheGen
		cfg := s.cfgStore.Load()
		// The GO_SETTINGS_CACHE_DISABLED rollback switch bypasses the cache
		// entirely: with it set, neither serve nor fill cached entries.
		if s.cached != nil && s.cached.cfg == cfg && !cfg.GoSettingsCacheDisabled {
			cached := s.cached.payload
			s.cacheMu.Unlock()
			return cached, nil
		}
		s.cacheMu.Unlock()

		dbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		payload, version, err := s.loadSettingsFromDB(dbCtx, cfg)
		if err != nil {
			return nil, err
		}

		s.cacheMu.Lock()
		if !cfg.GoSettingsCacheDisabled && s.cacheGen == gen && s.cfgStore.Load() == cfg {
			s.cached = &cachedSettingsPayload{cfg: cfg, payload: payload, version: version}
			s.verifiedAt = time.Now()
		}
		s.cacheMu.Unlock()
		return payload, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*SettingsPayload).Clone(), nil
	}
}

// currentCached returns the cached payload when it matches cfg and the cache is
// not disabled via the GO_SETTINGS_CACHE_DISABLED rollback switch.
func (s *Store) currentCached(cfg *config.Config) *cachedSettingsPayload {
	if cfg.GoSettingsCacheDisabled {
		return nil
	}
	s.cacheMu.Lock()
	c := s.cached
	s.cacheMu.Unlock()
	if c == nil || c.cfg != cfg {
		return nil
	}
	return c
}

func (s *Store) lastVerified() time.Time {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.verifiedAt
}

// readSettingsVersion returns the persisted monotonic settings version bumped
// by triggers on every settings_kv/api_presets write (0 while the version row
// does not exist yet, e.g. a database created before this schema was added).
// The trigger choice keeps foreign writers covered: any writer on the shared
// file bumps the version in the same transaction as its write.
func (s *Store) readSettingsVersion(ctx context.Context, critical bool) (uint64, error) {
	var ver uint64
	opts := []db.RunOption{db.WithMetricName("read_settings_version")}
	if critical {
		opts = append(opts, db.WithCritical())
	}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var v sql.NullInt64
		err := conn.QueryRowContext(ctx, `SELECT version FROM settings_version WHERE id = 1`).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ver = uint64(max(0, v.Int64))
		return nil
	}, opts...)
	return ver, err
}

// InvalidateCachedSettings drops the cached LoadSettings payload.
// Settings Store writes call it automatically; callers that mutate api_presets
// or settings_kv out-of-band (e.g. raw SQL) must invoke it to keep subsequent
// LoadSettings calls coherent.
func (s *Store) InvalidateCachedSettings() {
	s.cacheMu.Lock()
	s.cacheGen++
	s.cached = nil
	s.loadSF.Forget("load-settings")
	s.cacheMu.Unlock()
}

func cloneAny(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = cloneAny(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = cloneAny(val)
		}
		return out
	default:
		return v
	}
}

// Clone returns a private deep copy of the payload (nested ProviderConfig maps
// and slices are copied recursively; all other fields are value or string copies).
func (p *SettingsPayload) Clone() *SettingsPayload {
	if p == nil {
		return nil
	}
	out := &SettingsPayload{
		ActivePresetID:      p.ActivePresetID,
		UpstreamSocks5Proxy: p.UpstreamSocks5Proxy,
		WebhookURL:          p.WebhookURL,
		PromptOptimizer:     p.PromptOptimizer,
		AIAssistant:         p.AIAssistant,
		R2Backup:            p.R2Backup,
		NodeImage:           p.NodeImage,
	}
	if p.Presets != nil {
		out.Presets = make([]PresetRecord, len(p.Presets))
		for i := range p.Presets {
			out.Presets[i] = p.Presets[i]
			if pc := p.Presets[i].ProviderConfig; pc != nil {
				out.Presets[i].ProviderConfig = cloneAny(pc).(map[string]any)
			}
		}
	}
	return out
}

// loadSettingsFromDB reads the full settings payload plus the persisted
// settings version. The version is read BEFORE the payload: any settings write
// committed after that read bumps the version above it, so a later version
// check can always detect a payload that predates a write.
func (s *Store) loadSettingsFromDB(ctx context.Context, cfg *config.Config) (*SettingsPayload, uint64, error) {
	version, err := s.readSettingsVersion(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	reg, _ := secrets.NewRegistry(cfg, nil)

	var presets []PresetRecord
	err = s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, qerr := conn.QueryContext(ctx, `
			SELECT id, name, api_url, api_key, api_path, default_model, default_response_format,
			       supports_mask, prompt_guard, provider_kind, provider_config
			FROM api_presets
			ORDER BY position ASC, id ASC`)
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var p PresetRecord
			var defResp sql.NullString
			var suppMask, pGuard int
			var provKind, provCfg sql.NullString
			if serr := rows.Scan(
				&p.ID, &p.Name, &p.APIURL, &p.APIKey, &p.APIPath,
				&p.DefaultModel, &defResp, &suppMask, &pGuard, &provKind, &provCfg,
			); serr != nil {
				return serr
			}
			p.DefaultResponseFormat = defResp.String
			p.SupportsMask = suppMask != 0
			p.PromptGuard = pGuard != 0
			p.ProviderKind = provKind.String
			if provCfg.Valid && strings.TrimSpace(provCfg.String) != "" {
				p.ProviderConfig = apipaths.NormalizeProviderConfig(provCfg.String)
			}
			presets = append(presets, normalizePresetRecord(cfg, p))
		}
		return rows.Err()
	}, db.WithMetricName("load_api_presets"))
	if err != nil {
		return nil, 0, err
	}

	if len(presets) == 0 {
		defURL := ""
		defPath := apipaths.DefaultAPIPath
		defKey := ""
		if cfg != nil {
			defURL = strings.TrimRight(cfg.DefaultAPIURL, "/")
			defPath = apipaths.NormalizeAPIPath(cfg.DefaultAPIPath, cfg)
			defKey = defaultSecretRef(reg, "builtin-default-api-key", cfg.DefaultAPIKey)
		}
		presets = []PresetRecord{normalizePresetRecord(cfg, PresetRecord{
			ID:                    "default",
			Name:                  "Default",
			APIURL:                defURL,
			APIKey:                defKey,
			APIPath:               defPath,
			DefaultModel:          apipaths.DefaultModelForAPIPath(defPath, cfg),
			DefaultResponseFormat: "url",
			SupportsMask:          true,
			PromptGuard:           false,
			ProviderKind:          apipaths.ProviderKindOpenAI,
		})}
	}

	activeID, _, _ := s.readSettingValue(ctx, ActivePresetKey)
	if strings.TrimSpace(activeID) == "" {
		activeID = presets[0].ID
	}
	foundActive := false
	for _, p := range presets {
		if p.ID == activeID {
			foundActive = true
			break
		}
	}
	if !foundActive {
		activeID = presets[0].ID
	}

	proxyVal, foundProxy, _ := s.readSettingValue(ctx, UpstreamSocks5ProxyKey)
	if !foundProxy {
		defProxy := ""
		if cfg != nil {
			defProxy = cfg.DefaultUpstreamSocks5Proxy
		}
		proxyVal = defaultSecretRef(reg, "builtin-upstream-proxy", defProxy)
	} else {
		proxyVal = normalizeStoredSecret(reg, proxyVal, "SOCKS5 proxy URL", validators.NormalizeSocks5ProxyURL)
	}
	webhookURL, _, _ := s.readSettingValue(ctx, WebhookURLKey)
	webhookURL = normalizeStoredSecret(reg, webhookURL, "Webhook URL", validators.NormalizeWebhookURL)

	opt, err := s.LoadPromptOptimizerSettings(ctx)
	if err != nil {
		return nil, 0, err
	}
	aiAssist, err := s.LoadAIAssistantSettings(ctx)
	if err != nil {
		return nil, 0, err
	}
	r2, err := s.LoadR2BackupSettings(ctx)
	if err != nil {
		return nil, 0, err
	}
	ni, err := s.LoadNodeImageSettings(ctx)
	if err != nil {
		return nil, 0, err
	}

	return &SettingsPayload{
		ActivePresetID:      activeID,
		UpstreamSocks5Proxy: strings.TrimSpace(proxyVal),
		WebhookURL:          webhookURL,
		Presets:             presets,
		PromptOptimizer:     opt,
		AIAssistant:         aiAssist,
		R2Backup:            r2,
		NodeImage:           ni,
	}, version, nil
}

// FindPreset locates the requested presetID or falls back to ActivePresetID.
func (p *SettingsPayload) FindPreset(presetID *string) (PresetRecord, bool) {
	if p == nil || len(p.Presets) == 0 {
		return PresetRecord{}, false
	}
	if presetID != nil && strings.TrimSpace(*presetID) != "" {
		target := strings.TrimSpace(*presetID)
		for _, pr := range p.Presets {
			if pr.ID == target {
				return pr, true
			}
		}
		return PresetRecord{}, false
	}
	for _, pr := range p.Presets {
		if pr.ID == p.ActivePresetID {
			return pr, true
		}
	}
	return p.Presets[0], true
}

// LoadPromptOptimizerSettings reads and normalizes prompt_optimizer_settings.
func (s *Store) LoadPromptOptimizerSettings(ctx context.Context) (PromptOptimizerSettings, error) {
	cfg := s.cfgStore.Load()
	reg, _ := secrets.NewRegistry(cfg, nil)
	raw, found, err := s.readSettingValue(ctx, PromptOptimizerSettingsKey)
	if err != nil {
		return PromptOptimizerSettings{}, err
	}
	if found && strings.TrimSpace(raw) != "" {
		var m map[string]any
		if json.Unmarshal([]byte(raw), &m) == nil {
			return normalizePromptOptimizerSettings(cfg, reg, m), nil
		}
	}
	return defaultPromptOptimizerSettings(cfg, reg), nil
}

// SavePromptOptimizerSettings persists prompt_optimizer_settings into settings_kv.
func (s *Store) SavePromptOptimizerSettings(ctx context.Context, settings PromptOptimizerSettings) error {
	cfg := s.cfgStore.Load()
	reg, _ := secrets.NewRegistry(cfg, nil)
	norm := normalizePromptOptimizerSettings(cfg, reg, map[string]any{
		"enabled":         settings.Enabled,
		"api_url":         settings.APIURL,
		"api_key":         settings.APIKey,
		"model":           settings.Model,
		"timeout_seconds": settings.TimeoutSeconds,
	})
	b, err := json.Marshal(norm)
	if err != nil {
		return err
	}
	return s.SetSettingValue(ctx, PromptOptimizerSettingsKey, string(b))
}

// LoadAIAssistantSettings reads and normalizes ai_assistant_settings.
func (s *Store) LoadAIAssistantSettings(ctx context.Context) (AIAssistantSettings, error) {
	cfg := s.cfgStore.Load()
	raw, found, err := s.readSettingValue(ctx, AIAssistantSettingsKey)
	if err != nil {
		return AIAssistantSettings{}, err
	}
	if found && strings.TrimSpace(raw) != "" {
		var m map[string]any
		if json.Unmarshal([]byte(raw), &m) == nil {
			return normalizeAIAssistantSettings(cfg, m), nil
		}
	}
	return defaultAIAssistantSettings(cfg), nil
}
