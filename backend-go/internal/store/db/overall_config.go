package db

import (
	"context"
	"database/sql"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
)

// OverallConfigReloader owns baseCfg projection, SQLite overall_config_values reloads, and hot-reload listeners.
type OverallConfigReloader struct {
	db        *DB
	baseCfg   *config.Config
	cfgStore  *config.Store
	lookupEnv func(string) string

	// reloadMu serializes projections: concurrent Reload callers (startup, the
	// runtime metrics loop, settings writes) must not interleave row reads,
	// config swaps, or change callbacks.
	reloadMu sync.Mutex
	// startupCfg freezes the startup-effective snapshot captured by the first
	// successful Reload(true) projection (nil until then). Later projections
	// use it as the base so restart-required fields keep their startup values.
	startupCfg    *config.Config
	startupFrozen bool

	mu       sync.Mutex
	onChange []func(*config.Config)
}

// NewOverallConfigReloader constructs an OverallConfigReloader bound to database, baseCfg, and cfgStore.
func NewOverallConfigReloader(database *DB, baseCfg *config.Config, cfgStore *config.Store) *OverallConfigReloader {
	return &OverallConfigReloader{
		db:        database,
		baseCfg:   baseCfg.Clone(),
		cfgStore:  cfgStore,
		lookupEnv: os.Getenv,
	}
}

// WithLookupEnv overrides the environment lookup used during config row projection (for tests).
func (r *OverallConfigReloader) WithLookupEnv(fn func(string) string) *OverallConfigReloader {
	if fn != nil {
		r.lookupEnv = fn
	}
	return r
}

// OnChange registers a callback invoked after cfgStore swaps in an updated config.
func (r *OverallConfigReloader) OnChange(fn func(*config.Config)) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	r.onChange = append(r.onChange, fn)
	r.mu.Unlock()
}

// Reload reads overall_config_values from SQLite, swaps cfgStore if changed, and notifies listeners.
//
// Three config layers are kept apart: the environment baseline (baseCfg), the
// startup-effective snapshot of restart-required fields (frozen by the first
// successful Reload(true) projection), and the current hot values. Restart
// fields are only ever read from the database while startupCfg is unset;
// afterwards they stay frozen at their startup-effective values until the
// process restarts, so a database-side change to a restart-required value
// cannot silently rewrite a running process. Projections overlay only
// hot-reloadable rows onto the frozen snapshot, and removing a hot override
// re-resolves the field from its row (env value or registry default) instead
// of copying the previous snapshot.
func (r *OverallConfigReloader) Reload(ctx context.Context, includeRestartRequired bool) error {
	if r == nil || r.db == nil || r.cfgStore == nil {
		return nil
	}
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()

	base := r.baseCfg
	if r.startupFrozen {
		base = r.startupCfg
	}
	rows, err := r.db.ListOverallConfigValues(ctx)
	if err != nil {
		return err
	}
	includeRestart := includeRestartRequired && !r.startupFrozen
	updated := config.ApplyOverallConfigRows(base, rows, includeRestart, false, r.lookupEnv)
	if includeRestart {
		r.startupCfg = updated.Clone()
		r.startupFrozen = true
	}
	cur := r.cfgStore.Load()
	if !reflect.DeepEqual(cur, updated) {
		r.cfgStore.Swap(updated)
		r.mu.Lock()
		cbs := append([]func(*config.Config){}, r.onChange...)
		r.mu.Unlock()
		for _, fn := range cbs {
			fn(updated)
		}
	}
	return nil
}

// ListOverallConfigValues reads all rows from overall_config_values.
func (d *DB) ListOverallConfigValues(ctx context.Context) (map[string]config.OverallConfigRow, error) {
	out := make(map[string]config.OverallConfigRow)
	err := d.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT name, env_value, override_value, is_env_set, updated_at, override_updated_at
			 FROM overall_config_values`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var name string
			var envValue sql.NullString
			var overrideValue sql.NullString
			var isEnvSet int
			var updatedAt sql.NullString
			var overrideUpdatedAt sql.NullString
			if err := rows.Scan(&name, &envValue, &overrideValue, &isEnvSet, &updatedAt, &overrideUpdatedAt); err != nil {
				return err
			}
			row := config.OverallConfigRow{
				Name:      name,
				EnvValue:  envValue.String,
				IsEnvSet:  isEnvSet != 0,
				UpdatedAt: updatedAt.String,
			}
			if overrideValue.Valid {
				v := overrideValue.String
				row.OverrideValue = &v
			}
			if overrideUpdatedAt.Valid {
				v := overrideUpdatedAt.String
				row.OverrideUpdatedAt = &v
			}
			out[name] = row
		}
		return rows.Err()
	}, WithMetricName("list_overall_config_values"))
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SaveOverallConfigOverrides persists override updates (nil clears override) into overall_config_values and returns refreshed rows.
func (d *DB) SaveOverallConfigOverrides(ctx context.Context, updates map[string]*string, now time.Time) (map[string]config.OverallConfigRow, error) {
	nowStr := utils.UTCNow(now)
	if len(updates) > 0 {
		err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			for name, val := range updates {
				var ovVal any
				var ovUpd any
				if val != nil {
					ovVal = *val
					ovUpd = nowStr
				}
				if _, err := conn.ExecContext(
					ctx,
					`INSERT INTO overall_config_values (name, env_value, override_value, is_env_set, updated_at, override_updated_at)
					 VALUES (?, '', ?, 0, ?, ?)
					 ON CONFLICT(name) DO UPDATE SET
					   override_value = excluded.override_value,
					   override_updated_at = excluded.override_updated_at`,
					name, ovVal, nowStr, ovUpd,
				); err != nil {
					return err
				}
			}
			return nil
		}, WithMetricName("save_overall_config_overrides"))
		if err != nil {
			return nil, err
		}
	}
	return d.ListOverallConfigValues(ctx)
}

// SyncOverallConfigEnvValues upserts all OverallConfigRegistry environment snapshots into overall_config_values
// and scrubs legacy plaintext secret overrides when allowPlaintextSecrets is false.
func (d *DB) SyncOverallConfigEnvValues(
	ctx context.Context,
	lookupEnv func(string) (string, bool),
	allowPlaintextSecrets bool,
	now time.Time,
) (map[string]config.OverallConfigRow, []string, error) {
	if lookupEnv == nil {
		lookupEnv = func(string) (string, bool) { return "", false }
	}
	nowStr := utils.UTCNow(now)
	var scrubbed []string

	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		for _, spec := range config.OverallConfigRegistry {
			rawVal, isSet := lookupEnv(spec.Name)
			storedEnvValue := rawVal
			if spec.Secret {
				storedEnvValue = ""
			}
			isEnvInt := 0
			if isSet {
				isEnvInt = 1
			}
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO overall_config_values (
					name, env_value, override_value, is_env_set, updated_at, override_updated_at
				)
				VALUES (?, ?, NULL, ?, ?, NULL)
				ON CONFLICT(name) DO UPDATE SET
					env_value = excluded.env_value,
					is_env_set = excluded.is_env_set,
					updated_at = excluded.updated_at`,
				spec.Name, storedEnvValue, isEnvInt, nowStr,
			); err != nil {
				return err
			}

			if spec.Secret && !allowPlaintextSecrets {
				var overrideVal sql.NullString
				if err := conn.QueryRowContext(
					ctx,
					`SELECT override_value FROM overall_config_values WHERE name = ?`,
					spec.Name,
				).Scan(&overrideVal); err != nil && err != sql.ErrNoRows {
					return err
				}
				override := strings.TrimSpace(overrideVal.String)
				if override != "" {
					if _, isEnvRef := secrets.GetEnvVarRefName(override); !isEnvRef {
						if _, err := conn.ExecContext(
							ctx,
							`UPDATE overall_config_values
							 SET override_value = NULL, override_updated_at = NULL
							 WHERE name = ?`,
							spec.Name,
						); err != nil {
							return err
						}
						scrubbed = append(scrubbed, spec.Name)
					}
				}
			}
		}
		return nil
	}, WithMetricName("sync_overall_config_env_values"))
	if err != nil {
		return nil, nil, err
	}
	rows, err := d.ListOverallConfigValues(ctx)
	if err != nil {
		return nil, nil, err
	}
	return rows, scrubbed, nil
}
