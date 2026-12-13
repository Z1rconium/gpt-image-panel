package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// TestContainerLoadsPersistedConfigBeforePools pins the P1-4 startup order: a
// restart-required override stored in SQLite must be projected into cfgStore
// during app.New, before pools/semaphores/download budgets that read the config
// snapshot are constructed.
func TestContainerLoadsPersistedConfigBeforePools(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
		case "IMAGES_DIR":
			return filepath.Join(tmp, "images"), true
		case "THUMBNAILS_DIR":
			return filepath.Join(tmp, "images", "thumbs"), true
		case "MASKS_DIR":
			return filepath.Join(tmp, "images", "masks"), true
		case "ALLOW_UNAUTHENTICATED":
			return "true", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.MaxActiveGenerateJobs != 2 {
		t.Fatalf("env baseline MaxActiveGenerateJobs = %d, want default 2", cfg.MaxActiveGenerateJobs)
	}

	seedStore := config.NewStore(cfg)
	database, err := db.Open(seedStore, observability.NewMetricsStore(16), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := database.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	override := "8"
	if _, err := database.SaveOverallConfigOverrides(ctx, map[string]*string{
		"MAX_ACTIVE_GENERATE_JOBS": &override,
	}, time.Now().UTC()); err != nil {
		t.Fatalf("SaveOverallConfigOverrides: %v", err)
	}

	// Fresh env-only store for the container: app.New must pull the persisted
	// value in before returning.
	cfgStore := config.NewStore(cfg)
	c, err := New(ctx, cfgStore, nil, WithDB(database))
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer c.Shutdown(context.Background())

	got := cfgStore.Load()
	if got.MaxActiveGenerateJobs != 8 {
		t.Fatalf("MaxActiveGenerateJobs after app.New = %d, want 8 from overall_config_values", got.MaxActiveGenerateJobs)
	}
	if got.AIAssistantMaxConcurrency != 8 {
		t.Fatalf("derived AIAssistantMaxConcurrency after app.New = %d, want 8", got.AIAssistantMaxConcurrency)
	}
	if got.MaxUpstreamImageBytesPerTaskMB != 50 {
		t.Fatalf("derived download budget after app.New = %d, want env default 50", got.MaxUpstreamImageBytesPerTaskMB)
	}

	// A later hot reload keeps the restart-required startup value.
	if err := c.Reloader.Reload(ctx, false); err != nil {
		t.Fatalf("hot Reload: %v", err)
	}
	if got := cfgStore.Load(); got.MaxActiveGenerateJobs != 8 {
		t.Fatalf("hot reload dropped restart-required value: %d", got.MaxActiveGenerateJobs)
	}
}
