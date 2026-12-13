package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"golang.org/x/sync/singleflight"
)

const (
	r2BackupSettingsKey  = "r2_backup_settings"
	nodeImageSettingsKey = "nodeimage_settings"
)

// Store provides settings_kv persistence reads matching backend/app/repositories/settings.py.
type Store struct {
	db       *db.DB
	cfgStore *config.Store

	// LoadSettings results are cached in-process and invalidated by every
	// successful settings write and config swap; concurrent loads share one
	// DB roundtrip via singleflight.
	cacheMu  sync.Mutex
	cacheGen uint64
	cached   *cachedSettingsPayload
	loadSF   singleflight.Group

	// verifiedAt is when the cached payload last matched the persisted
	// settings version; it bounds how long the cache may serve unverified data.
	verifiedAt time.Time
	// pollInterval caps how long a cached read may go without re-checking the
	// persisted settings version; staleServeWindow caps serving the cache when
	// that check errors. Fields (not constants) so tests can shorten them.
	pollInterval     time.Duration
	staleServeWindow time.Duration
}

// Settings cache staleness bounds. Ordinary readers re-verify the persisted
// settings version at most once per poll interval, so cross-instance writes
// become visible within roughly that period; critical readers verify on every
// call.
const (
	settingsVersionPollInterval = 2 * time.Second
	settingsStaleServeWindow    = 10 * time.Second
)

// cachedSettingsPayload pins the payload to the config snapshot it was
// normalized under, so config reloads invalidate the cache by identity, and to
// the persisted settings version observed before the payload was read.
type cachedSettingsPayload struct {
	cfg     *config.Config
	payload *SettingsPayload
	version uint64
}

// NewStore creates a settings Store.
func NewStore(database *db.DB, cfgStore *config.Store) *Store {
	return &Store{
		db:               database,
		cfgStore:         cfgStore,
		pollInterval:     settingsVersionPollInterval,
		staleServeWindow: settingsStaleServeWindow,
	}
}

func defaultEnvBackedSecretRef(_ string, envVar, rawVal string) string {
	trimmed := strings.TrimSpace(rawVal)
	if trimmed == "" {
		return ""
	}
	if envName, ok := secrets.GetEnvVarRefName(trimmed); ok {
		return "${" + envName + "}"
	}
	return "${" + envVar + "}"
}

func normalizeR2KeyPrefix(val any, def string) string {
	raw := def
	if val != nil {
		raw = fmt.Sprint(val)
	}
	return settingsschema.NormalizeR2KeyPrefix(raw)
}

func defaultR2BackupSettings(cfg *config.Config) settingsschema.R2BackupSettings {
	endpoint := ""
	if cfg != nil && cfg.R2EndpointURL != "" {
		if norm, err := validators.NormalizeR2EndpointURL(cfg.R2EndpointURL); err == nil {
			endpoint = norm
		}
	}
	region := "auto"
	prefix := "gallery/"
	bucket := ""
	enabled := false
	intervalHours := 0
	akRef := ""
	skRef := ""
	if cfg != nil {
		enabled = cfg.R2BackupEnabled
		bucket = cfg.R2BucketName
		if cfg.R2Region != "" {
			region = cfg.R2Region
		}
		prefix = normalizeR2KeyPrefix(cfg.R2KeyPrefix, "gallery/")
		intervalHours = max(0, cfg.R2SyncIntervalHours)
		akRef = defaultEnvBackedSecretRef("builtin-r2-access-key-id", "R2_ACCESS_KEY_ID", cfg.R2AccessKeyID)
		skRef = defaultEnvBackedSecretRef("builtin-r2-secret-access-key", "R2_SECRET_ACCESS_KEY", cfg.R2SecretAccessKey)
		// If direct non-empty secret configured and builtin entry exists, match Python _default_env_backed_secret_reference.
		if cfg.R2AccessKeyID != "" && endpoint != "" && !strings.Contains(cfg.R2AccessKeyID, "${") {
			akRef = "builtin-r2-access-key-id"
		}
		if cfg.R2SecretAccessKey != "" && endpoint != "" && !strings.Contains(cfg.R2SecretAccessKey, "${") {
			skRef = "builtin-r2-secret-access-key"
		}
	}
	return settingsschema.R2BackupSettings{
		Enabled:           enabled,
		EndpointURL:       endpoint,
		BucketName:        bucket,
		Region:            region,
		KeyPrefix:         prefix,
		AccessKeyID:       akRef,
		SecretAccessKey:   skRef,
		SyncIntervalHours: intervalHours,
	}
}

func coerceBool(v any, def bool) bool {
	if v == nil {
		return def
	}
	switch t := v.(type) {
	case bool:
		return t
	case int:
		return t != 0
	case int64:
		return t != 0
	case float64:
		return t != 0
	case string:
		s := strings.ToLower(strings.TrimSpace(t))
		switch s {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		default:
			return def
		}
	default:
		return def
	}
}

func coerceNonNegInt(v any, def int) int {
	if v == nil {
		return max(0, def)
	}
	switch t := v.(type) {
	case int:
		return max(0, t)
	case int64:
		return max(0, int(t))
	case float64:
		if t < 0 || t != float64(int(t)) {
			return 0
		}
		return int(t)
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return max(0, int(i))
		}
		return 0
	default:
		return 0
	}
}

func strFromMap(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func normalizeR2BackupSettings(cfg *config.Config, raw map[string]any) settingsschema.R2BackupSettings {
	def := defaultR2BackupSettings(cfg)
	if raw == nil {
		return def
	}
	endpoint := ""
	if norm, err := validators.NormalizeR2EndpointURL(strFromMap(raw, "endpoint_url")); err == nil {
		endpoint = norm
	}
	if endpoint == "" {
		endpoint = def.EndpointURL
	}
	bucket := strFromMap(raw, "bucket_name")
	if bucket == "" {
		bucket = def.BucketName
	}
	region := strFromMap(raw, "region")
	if region == "" {
		region = def.Region
	}
	ak := strFromMap(raw, "access_key_id")
	if ak == "" {
		ak = def.AccessKeyID
	}
	sk := strFromMap(raw, "secret_access_key")
	if sk == "" {
		sk = def.SecretAccessKey
	}
	return settingsschema.R2BackupSettings{
		Enabled:           def.Enabled || coerceBool(raw["enabled"], def.Enabled),
		EndpointURL:       endpoint,
		BucketName:        bucket,
		Region:            region,
		KeyPrefix:         normalizeR2KeyPrefix(raw["key_prefix"], def.KeyPrefix),
		AccessKeyID:       ak,
		SecretAccessKey:   sk,
		SyncIntervalHours: coerceNonNegInt(raw["sync_interval_hours"], def.SyncIntervalHours),
	}
}

func normalizeTypedR2BackupSettings(cfg *config.Config, val settingsschema.R2BackupSettings) settingsschema.R2BackupSettings {
	def := defaultR2BackupSettings(cfg)
	endpoint := ""
	if norm, err := validators.NormalizeR2EndpointURL(strings.TrimSpace(val.EndpointURL)); err == nil {
		endpoint = norm
	}
	if endpoint == "" {
		endpoint = def.EndpointURL
	}
	bucket := strings.TrimSpace(val.BucketName)
	if bucket == "" {
		bucket = def.BucketName
	}
	region := strings.TrimSpace(val.Region)
	if region == "" {
		region = def.Region
	}
	ak := strings.TrimSpace(val.AccessKeyID)
	if ak == "" {
		ak = def.AccessKeyID
	}
	sk := strings.TrimSpace(val.SecretAccessKey)
	if sk == "" {
		sk = def.SecretAccessKey
	}
	return settingsschema.R2BackupSettings{
		Enabled:           def.Enabled || val.Enabled,
		EndpointURL:       endpoint,
		BucketName:        bucket,
		Region:            region,
		KeyPrefix:         settingsschema.NormalizeR2KeyPrefix(val.KeyPrefix),
		AccessKeyID:       ak,
		SecretAccessKey:   sk,
		SyncIntervalHours: max(0, val.SyncIntervalHours),
	}
}

func defaultNodeImageSettings(cfg *config.Config) settingsschema.NodeImageSettings {
	apiRef := ""
	if cfg != nil && cfg.NodeImageAPIKey != "" {
		if strings.Contains(cfg.NodeImageAPIKey, "${") {
			apiRef = defaultEnvBackedSecretRef("builtin-nodeimage-api-key", "NODEIMAGE_API_KEY", cfg.NodeImageAPIKey)
		} else {
			apiRef = "builtin-nodeimage-api-key"
		}
	}
	return settingsschema.NodeImageSettings{
		Enabled: false,
		APIKey:  apiRef,
	}
}

func normalizeNodeImageSettings(cfg *config.Config, raw map[string]any) settingsschema.NodeImageSettings {
	def := defaultNodeImageSettings(cfg)
	if raw == nil {
		return def
	}
	apiKey := strFromMap(raw, "api_key")
	if apiKey == "" {
		apiKey = def.APIKey
	}
	return settingsschema.NodeImageSettings{
		Enabled: coerceBool(raw["enabled"], def.Enabled),
		APIKey:  apiKey,
	}
}

func normalizeTypedNodeImageSettings(cfg *config.Config, val settingsschema.NodeImageSettings) settingsschema.NodeImageSettings {
	def := defaultNodeImageSettings(cfg)
	apiKey := strings.TrimSpace(val.APIKey)
	if apiKey == "" {
		apiKey = def.APIKey
	}
	return settingsschema.NodeImageSettings{
		Enabled: val.Enabled,
		APIKey:  apiKey,
	}
}

func (s *Store) readSettingValue(ctx context.Context, key string) (string, bool, error) {
	var raw string
	var found bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		err := conn.QueryRowContext(ctx, `SELECT value FROM settings_kv WHERE key = ?`, key).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	}, db.WithMetricName("read_setting_kv"))
	return raw, found, err
}

// LoadR2BackupSettings reads and normalizes R2 backup settings from settings_kv + Config defaults.
func (s *Store) LoadR2BackupSettings(ctx context.Context) (settingsschema.R2BackupSettings, error) {
	cfg := s.cfgStore.Load()
	raw, found, err := s.readSettingValue(ctx, r2BackupSettingsKey)
	if err != nil {
		return settingsschema.R2BackupSettings{}, err
	}
	if found && strings.TrimSpace(raw) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			return normalizeR2BackupSettings(cfg, parsed), nil
		}
	}
	return defaultR2BackupSettings(cfg), nil
}

// LoadNodeImageSettings reads and normalizes NodeImage settings from settings_kv + Config defaults.
func (s *Store) LoadNodeImageSettings(ctx context.Context) (settingsschema.NodeImageSettings, error) {
	cfg := s.cfgStore.Load()
	raw, found, err := s.readSettingValue(ctx, nodeImageSettingsKey)
	if err != nil {
		return settingsschema.NodeImageSettings{}, err
	}
	if found && strings.TrimSpace(raw) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			return normalizeNodeImageSettings(cfg, parsed), nil
		}
	}
	return defaultNodeImageSettings(cfg), nil
}
