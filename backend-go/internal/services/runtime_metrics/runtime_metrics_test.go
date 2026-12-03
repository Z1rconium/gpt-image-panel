package runtimemetrics

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func TestRuntimeMetricsRefreshAndConfigHotReload(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")

	baseCfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfgStore := config.NewStore(baseCfg)
	metrics := observability.NewMetricsStore(100)
	d, err := db.Open(cfgStore, metrics, slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO overall_config_values (name, env_value, override_value, is_env_set, updated_at, override_updated_at)
			 VALUES ('ENABLE_METRICS', 'false', 'true', 0, '2026-01-01', '2026-01-01')`,
		)
		return err
	}); err != nil {
		t.Fatalf("insert override: %v", err)
	}

	reloader := db.NewOverallConfigReloader(d, baseCfg, cfgStore)
	svc := New(cfgStore, reloader, d, coordination.NewStore(d), metrics, slog.Default())
	if err := svc.RefreshOnce(ctx); err != nil {
		t.Fatalf("RefreshOnce: %v", err)
	}
	if !cfgStore.Load().EnableMetrics {
		t.Fatal("expected EnableMetrics=true after RefreshOnce hot-reload")
	}

	snap := svc.Snapshot(ctx)
	if !snap.Enabled || snap.WorkerID != svc.WorkerID() || len(snap.Workers) != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}
