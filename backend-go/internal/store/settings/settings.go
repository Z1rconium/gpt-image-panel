package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const (
	r2BackupSettingsKey  = "r2_backup_settings"
	nodeImageSettingsKey = "nodeimage_settings"
)

// Store provides settings_kv persistence reads matching backend/app/repositories/settings.py.
type Store struct {
	db       *db.DB
	cfgStore *config.Store
}

// NewStore creates a settings Store.
func NewStore(database *db.DB, cfgStore *config.Store) *Store {
	return &Store{db: database, cfgStore: cfgStore}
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
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parts := strings.Split(strings.Trim(raw, "/"), "/")
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	return strings.Join(nonEmpty, "/") + "/"
}

func defaultR2BackupSettings(cfg *config.Config) map[string]any {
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
	return map[string]any{
		"enabled":             enabled,
		"endpoint_url":        endpoint,
		"bucket_name":         bucket,
		"region":              region,
		"key_prefix":          prefix,
		"access_key_id":       akRef,
		"secret_access_key":   skRef,
		"sync_interval_hours": intervalHours,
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

func normalizeR2BackupSettings(cfg *config.Config, raw map[string]any) map[string]any {
	def := defaultR2BackupSettings(cfg)
	if raw == nil {
		return def
	}
	endpoint := ""
	if norm, err := validators.NormalizeR2EndpointURL(strFromMap(raw, "endpoint_url")); err == nil {
		endpoint = norm
	}
	if endpoint == "" {
		endpoint = def["endpoint_url"].(string)
	}
	bucket := strFromMap(raw, "bucket_name")
	if bucket == "" {
		bucket = def["bucket_name"].(string)
	}
	region := strFromMap(raw, "region")
	if region == "" {
		region = def["region"].(string)
	}
	ak := strFromMap(raw, "access_key_id")
	if ak == "" {
		ak = def["access_key_id"].(string)
	}
	sk := strFromMap(raw, "secret_access_key")
	if sk == "" {
		sk = def["secret_access_key"].(string)
	}
	return map[string]any{
		"enabled":             def["enabled"].(bool) || coerceBool(raw["enabled"], def["enabled"].(bool)),
		"endpoint_url":        endpoint,
		"bucket_name":         bucket,
		"region":              region,
		"key_prefix":          normalizeR2KeyPrefix(raw["key_prefix"], def["key_prefix"].(string)),
		"access_key_id":       ak,
		"secret_access_key":   sk,
		"sync_interval_hours": coerceNonNegInt(raw["sync_interval_hours"], def["sync_interval_hours"].(int)),
	}
}

func defaultNodeImageSettings(cfg *config.Config) map[string]any {
	apiRef := ""
	if cfg != nil && cfg.NodeImageAPIKey != "" {
		if strings.Contains(cfg.NodeImageAPIKey, "${") {
			apiRef = defaultEnvBackedSecretRef("builtin-nodeimage-api-key", "NODEIMAGE_API_KEY", cfg.NodeImageAPIKey)
		} else {
			apiRef = "builtin-nodeimage-api-key"
		}
	}
	return map[string]any{
		"enabled": false,
		"api_key": apiRef,
	}
}

func normalizeNodeImageSettings(cfg *config.Config, raw map[string]any) map[string]any {
	def := defaultNodeImageSettings(cfg)
	if raw == nil {
		return def
	}
	apiKey := strFromMap(raw, "api_key")
	if apiKey == "" {
		apiKey = def["api_key"].(string)
	}
	return map[string]any{
		"enabled": coerceBool(raw["enabled"], def["enabled"].(bool)),
		"api_key": apiKey,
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
func (s *Store) LoadR2BackupSettings(ctx context.Context) (map[string]any, error) {
	cfg := s.cfgStore.Load()
	raw, found, err := s.readSettingValue(ctx, r2BackupSettingsKey)
	if err != nil {
		return nil, err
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
func (s *Store) LoadNodeImageSettings(ctx context.Context) (map[string]any, error) {
	cfg := s.cfgStore.Load()
	raw, found, err := s.readSettingValue(ctx, nodeImageSettingsKey)
	if err != nil {
		return nil, err
	}
	if found && strings.TrimSpace(raw) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			return normalizeNodeImageSettings(cfg, parsed), nil
		}
	}
	return defaultNodeImageSettings(cfg), nil
}
