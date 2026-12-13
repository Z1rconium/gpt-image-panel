package db

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

func strPtr(v string) *string { return &v }

// newReloaderDB opens a schema-ready DB plus the environment baseline used as the
// reloader's base layer.
func newReloaderDB(t *testing.T) (*DB, *config.Store, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	base, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return dir, true
		case "DATABASE_FILE":
			return filepath.Join(dir, "app.sqlite3"), true
		case "IMAGES_DIR":
			return filepath.Join(dir, "images"), true
		case "THUMBNAILS_DIR":
			return filepath.Join(dir, "thumbs"), true
		case "MASKS_DIR":
			return filepath.Join(dir, "masks"), true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfgStore := config.NewStore(base)
	database, err := Open(cfgStore, observability.NewMetricsStore(16), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	return database, cfgStore, base
}

// TestOverallConfigReloaderFreezesRestartRequired covers the P1-4 matrix:
// startup load, repeated hot reloads, DB-side changes while running, and
// override clearing. A restart-required override captured at startup must stay
// stable across any number of hot reloads (derived values included), while a
// hot override keeps following the database and falls back to its env/default
// value once cleared.
func TestOverallConfigReloaderFreezesRestartRequired(t *testing.T) {
	t.Parallel()

	database, cfgStore, base := newReloaderDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	set := func(updates map[string]*string) {
		t.Helper()
		if _, err := database.SaveOverallConfigOverrides(ctx, updates, now); err != nil {
			t.Fatalf("SaveOverallConfigOverrides: %v", err)
		}
	}

	set(map[string]*string{
		"MAX_ACTIVE_GENERATE_JOBS": strPtr("8"),  // restart-required
		"MAX_FILE_SIZE_MB":         strPtr("80"), // hot
	})

	r := NewOverallConfigReloader(database, base, cfgStore)
	if err := r.Reload(ctx, true); err != nil {
		t.Fatalf("startup Reload: %v", err)
	}
	got := cfgStore.Load()
	if got.MaxActiveGenerateJobs != 8 {
		t.Fatalf("startup: MaxActiveGenerateJobs = %d, want 8", got.MaxActiveGenerateJobs)
	}
	if got.AIAssistantMaxConcurrency != 8 {
		t.Fatalf("startup: derived AIAssistantMaxConcurrency = %d, want 8", got.AIAssistantMaxConcurrency)
	}
	if got.MaxFileSizeMB != 80 {
		t.Fatalf("startup: MaxFileSizeMB = %d, want 80", got.MaxFileSizeMB)
	}
	if got.MaxUpstreamImageBytesPerTaskMB != 80 {
		t.Fatalf("startup: derived download budget = %d, want 80", got.MaxUpstreamImageBytesPerTaskMB)
	}

	// Repeated hot reloads must not drop restart-required values back to the
	// environment baseline (the P1-4 regression: 8 -> 2).
	for i := 0; i < 3; i++ {
		if err := r.Reload(ctx, false); err != nil {
			t.Fatalf("hot Reload %d: %v", i, err)
		}
		if got = cfgStore.Load(); got.MaxActiveGenerateJobs != 8 || got.AIAssistantMaxConcurrency != 8 {
			t.Fatalf("hot reload %d dropped restart-required values: active=%d assistant=%d", i, got.MaxActiveGenerateJobs, got.AIAssistantMaxConcurrency)
		}
		if got.MaxFileSizeMB != 80 {
			t.Fatalf("hot reload %d lost hot override: MaxFileSizeMB = %d", i, got.MaxFileSizeMB)
		}
	}

	// A second instance changes both kinds of fields in the database.
	set(map[string]*string{
		"MAX_ACTIVE_GENERATE_JOBS": strPtr("16"),
		"MAX_FILE_SIZE_MB":         strPtr("120"),
	})
	if err := r.Reload(ctx, false); err != nil {
		t.Fatalf("hot Reload after DB change: %v", err)
	}
	got = cfgStore.Load()
	if got.MaxActiveGenerateJobs != 8 || got.AIAssistantMaxConcurrency != 8 {
		t.Fatalf("restart-required change applied without restart: active=%d assistant=%d", got.MaxActiveGenerateJobs, got.AIAssistantMaxConcurrency)
	}
	if got.MaxFileSizeMB != 120 {
		t.Fatalf("hot override change not applied: MaxFileSizeMB = %d, want 120", got.MaxFileSizeMB)
	}

	// Clearing overrides: the restart-required field keeps its frozen
	// startup-effective value while running; the hot field re-resolves to the
	// registry default instead of copying the previous snapshot.
	set(map[string]*string{
		"MAX_ACTIVE_GENERATE_JOBS": nil,
		"MAX_FILE_SIZE_MB":         nil,
	})
	if err := r.Reload(ctx, false); err != nil {
		t.Fatalf("hot Reload after clear: %v", err)
	}
	got = cfgStore.Load()
	if got.MaxActiveGenerateJobs != 8 || got.AIAssistantMaxConcurrency != 8 {
		t.Fatalf("cleared restart-required override did not stay at frozen startup value: active=%d assistant=%d", got.MaxActiveGenerateJobs, got.AIAssistantMaxConcurrency)
	}
	if got.MaxFileSizeMB != 50 {
		t.Fatalf("cleared hot override did not fall back to env default: MaxFileSizeMB = %d, want 50", got.MaxFileSizeMB)
	}
	if got.MaxUpstreamImageBytesPerTaskMB != 50 {
		t.Fatalf("derived download budget did not follow the cleared hot value: %d, want 50", got.MaxUpstreamImageBytesPerTaskMB)
	}

	// A simulated restart (fresh reloader over the same rows) reads the
	// post-clear database state: no override left, env defaults apply.
	restartStore := config.NewStore(base)
	r2 := NewOverallConfigReloader(database, base, restartStore)
	if err := r2.Reload(ctx, true); err != nil {
		t.Fatalf("restart Reload: %v", err)
	}
	if got := restartStore.Load(); got.MaxActiveGenerateJobs != 2 {
		t.Fatalf("after clear + restart: MaxActiveGenerateJobs = %d, want env default 2", got.MaxActiveGenerateJobs)
	}
}

// TestOverallConfigReloaderSerializesReloads hammers Reload concurrently while
// overrides flip underneath; with -race it proves projections and callback
// delivery do not interleave (single-flight reload serialization).
func TestOverallConfigReloaderSerializesReloads(t *testing.T) {
	t.Parallel()

	database, cfgStore, base := newReloaderDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	if _, err := database.SaveOverallConfigOverrides(ctx, map[string]*string{
		"MAX_ACTIVE_GENERATE_JOBS": strPtr("4"),
		"ENABLE_METRICS":           strPtr("true"),
	}, now); err != nil {
		t.Fatalf("SaveOverallConfigOverrides: %v", err)
	}

	r := NewOverallConfigReloader(database, base, cfgStore)
	var callbacks sync.Mutex
	seen := 0
	r.OnChange(func(*config.Config) {
		callbacks.Lock()
		seen++
		callbacks.Unlock()
	})

	if err := r.Reload(ctx, true); err != nil {
		t.Fatalf("startup Reload: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				var err error
				if g%2 == 0 {
					err = r.Reload(ctx, false)
				} else {
					err = r.Reload(ctx, true)
				}
				if err != nil {
					t.Errorf("concurrent Reload: %v", err)
					return
				}
			}
		}(g)
	}
	// Flip a hot override while reloads run.
	for i := 0; i < 5; i++ {
		val := "false"
		if i%2 == 0 {
			val = "true"
		}
		if _, err := database.SaveOverallConfigOverrides(ctx, map[string]*string{"ENABLE_METRICS": strPtr(val)}, now); err != nil {
			t.Fatalf("SaveOverallConfigOverrides while reloading: %v", err)
		}
	}
	wg.Wait()

	got := cfgStore.Load()
	if got.MaxActiveGenerateJobs != 4 {
		t.Fatalf("concurrent reloads lost restart-required value: %d", got.MaxActiveGenerateJobs)
	}
	callbacks.Lock()
	defer callbacks.Unlock()
	if seen < 1 {
		t.Fatalf("expected at least one change callback, got %d", seen)
	}
}
