package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// WriteGuard coordinates in-process settings writes so concurrent reads do not
// observe or re-apply pre-commit state while a mutation is in flight.
type WriteGuard struct {
	mu      sync.Mutex
	pending atomic.Bool
	gen     atomic.Uint64
}

// Begin acquires the write lock, increments generation, and marks write pending.
func (g *WriteGuard) Begin() func() {
	g.mu.Lock()
	g.gen.Add(1)
	g.pending.Store(true)
	return func() {
		g.pending.Store(false)
		g.mu.Unlock()
	}
}

// Generation returns the monotonic write generation.
func (g *WriteGuard) Generation() uint64 {
	return g.gen.Load()
}

// Pending reports whether a write is currently in flight.
func (g *WriteGuard) Pending() bool {
	return g.pending.Load()
}

func upsertSettingOnConn(ctx context.Context, conn *sql.Conn, key, value string) error {
	_, err := conn.ExecContext(
		ctx,
		`INSERT INTO settings_kv (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// ReplaceSettings atomically persists api_presets and settings_kv entries in a single write transaction.
func (s *Store) ReplaceSettings(ctx context.Context, payload *SettingsPayload, now time.Time) error {
	if payload == nil {
		return nil
	}
	cfg := s.cfgStore.Load()
	nowStr := utils.UTCNow(now)

	presets := make([]PresetRecord, 0, len(payload.Presets))
	seenIDs := make(map[string]bool, len(payload.Presets))
	for _, p := range payload.Presets {
		norm := normalizePresetRecord(cfg, p)
		if norm.ID == "" || seenIDs[norm.ID] {
			continue
		}
		seenIDs[norm.ID] = true
		if norm.Name == "" {
			norm.Name = "Untitled preset"
		}
		if norm.ProviderKind == apipaths.ProviderKindAsyncJSON && norm.ProviderConfig != nil {
			norm.SupportsMask = provider.ProviderCapabilitiesFromRaw(norm.ProviderConfig).Mask
		}
		presets = append(presets, norm)
	}
	if len(presets) == 0 {
		return nil
	}

	activeID := strings.TrimSpace(payload.ActivePresetID)
	if !seenIDs[activeID] {
		activeID = presets[0].ID
	}

	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM api_presets`); err != nil {
			return err
		}
		for pos, p := range presets {
			var provCfg any
			if p.ProviderConfig != nil {
				b, err := utils.MarshalNoEscapeHTML(p.ProviderConfig)
				if err != nil {
					return err
				}
				provCfg = string(b)
			}
			var defResp any
			if p.ProviderKind == apipaths.ProviderKindAsyncJSON {
				defResp = ""
			} else {
				defResp = p.DefaultResponseFormat
			}
			suppMask := 0
			if p.SupportsMask {
				suppMask = 1
			}
			pGuard := 0
			if p.PromptGuard {
				pGuard = 1
			}
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO api_presets (
					id, name, api_url, api_key, api_path, default_model,
					default_response_format, supports_mask, position,
					created_at, updated_at, prompt_guard, provider_kind, provider_config
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				p.ID, p.Name, p.APIURL, p.APIKey, p.APIPath, p.DefaultModel,
				defResp, suppMask, pos,
				nowStr, nowStr, pGuard, p.ProviderKind, provCfg,
			); err != nil {
				return err
			}
		}

		if err := upsertSettingOnConn(ctx, conn, ActivePresetKey, activeID); err != nil {
			return err
		}
		if err := upsertSettingOnConn(ctx, conn, UpstreamSocks5ProxyKey, strings.TrimSpace(payload.UpstreamSocks5Proxy)); err != nil {
			return err
		}
		if err := upsertSettingOnConn(ctx, conn, WebhookURLKey, strings.TrimSpace(payload.WebhookURL)); err != nil {
			return err
		}
		return nil
	}, db.WithMetricName("replace_settings"))
	if err == nil {
		s.InvalidateCachedSettings()
	}
	return err
}

// SaveAIAssistantSettings normalizes and persists ai_assistant_settings into settings_kv.
func (s *Store) SaveAIAssistantSettings(ctx context.Context, val AIAssistantSettings) error {
	cfg := s.cfgStore.Load()
	norm := normalizeAIAssistantSettings(cfg, map[string]any{
		"enabled":                    val.Enabled,
		"vision_model":               val.VisionModel,
		"agent_enabled":              val.AgentEnabled,
		"agent_model":                val.AgentModel,
		"agent_max_tool_rounds":      val.AgentMaxToolRounds,
		"agent_system_prompt":        val.AgentSystemPrompt,
		"agent_web_search_enabled":   val.AgentWebSearchEnabled,
		"agent_web_search_supported": val.AgentWebSearchSupp,
	})
	b, err := json.Marshal(norm)
	if err != nil {
		return err
	}
	return s.SetSettingValue(ctx, AIAssistantSettingsKey, string(b))
}

// SaveR2BackupSettings normalizes and persists r2_backup_settings into settings_kv.
func (s *Store) SaveR2BackupSettings(ctx context.Context, val settingsschema.R2BackupSettings) error {
	cfg := s.cfgStore.Load()
	norm := normalizeTypedR2BackupSettings(cfg, val)
	b, err := json.Marshal(norm)
	if err != nil {
		return err
	}
	return s.SetSettingValue(ctx, r2BackupSettingsKey, string(b))
}

// SaveNodeImageSettings normalizes and persists nodeimage_settings into settings_kv.
func (s *Store) SaveNodeImageSettings(ctx context.Context, val settingsschema.NodeImageSettings) error {
	cfg := s.cfgStore.Load()
	norm := normalizeTypedNodeImageSettings(cfg, val)
	b, err := json.Marshal(norm)
	if err != nil {
		return err
	}
	return s.SetSettingValue(ctx, nodeImageSettingsKey, string(b))
}

// BackfillDefaultsIfEmpty persists normalized R2/NodeImage env defaults when missing from settings_kv.
func (s *Store) BackfillDefaultsIfEmpty(ctx context.Context) error {
	cfg := s.cfgStore.Load()
	rawR2, foundR2, err := s.readSettingValue(ctx, r2BackupSettingsKey)
	if err != nil {
		return err
	}
	r2Empty := !foundR2 || strings.TrimSpace(rawR2) == ""
	if !r2Empty {
		var parsed map[string]any
		if json.Unmarshal([]byte(rawR2), &parsed) == nil && !hasR2StorageValues(normalizeR2BackupSettings(cfg, parsed)) {
			r2Empty = true
		}
	}
	if r2Empty {
		defR2 := defaultR2BackupSettings(cfg)
		if hasR2StorageValues(defR2) {
			if err := s.SaveR2BackupSettings(ctx, defR2); err != nil {
				return err
			}
		}
	}

	rawNI, foundNI, err := s.readSettingValue(ctx, nodeImageSettingsKey)
	if err != nil {
		return err
	}
	niEmpty := !foundNI || strings.TrimSpace(rawNI) == ""
	if !niEmpty {
		var parsed map[string]any
		if json.Unmarshal([]byte(rawNI), &parsed) == nil && !hasNodeImageStorageValues(normalizeNodeImageSettings(cfg, parsed)) {
			niEmpty = true
		}
	}
	if niEmpty {
		defNI := defaultNodeImageSettings(cfg)
		if hasNodeImageStorageValues(defNI) {
			if err := s.SaveNodeImageSettings(ctx, defNI); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasR2StorageValues(v settingsschema.R2BackupSettings) bool {
	return v.Enabled ||
		v.SyncIntervalHours > 0 ||
		strings.TrimSpace(v.EndpointURL) != "" ||
		strings.TrimSpace(v.BucketName) != "" ||
		strings.TrimSpace(v.AccessKeyID) != "" ||
		strings.TrimSpace(v.SecretAccessKey) != ""
}

func hasNodeImageStorageValues(v settingsschema.NodeImageSettings) bool {
	return v.Enabled || strings.TrimSpace(v.APIKey) != ""
}
