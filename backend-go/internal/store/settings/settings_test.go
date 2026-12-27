package settings

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func TestLoadR2AndNodeImageSettings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		case "R2_ENDPOINT_URL":
			return "https://acct.r2.cloudflarestorage.com", true
		case "R2_BUCKET_NAME":
			return "bkt", true
		case "R2_ACCESS_KEY_ID":
			return "ak_direct", true
		case "R2_SECRET_ACCESS_KEY":
			return "sk_direct", true
		case "NODEIMAGE_API_KEY":
			return "ni_direct", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}

	st := NewStore(database, cfgStore)
	r2, err := st.LoadR2BackupSettings(context.Background())
	if err != nil || r2.AccessKeyID != "builtin-r2-access-key-id" || r2.KeyPrefix != "gallery/" {
		t.Fatalf("LoadR2BackupSettings got (%+v, %v)", r2, err)
	}
	ni, err := st.LoadNodeImageSettings(context.Background())
	if err != nil || ni.APIKey != "builtin-nodeimage-api-key" || ni.Enabled != false {
		t.Fatalf("LoadNodeImageSettings got (%+v, %v)", ni, err)
	}

	if err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), `INSERT INTO settings_kv (key, value) VALUES ('nodeimage_settings', '{"enabled":true}')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ni2, err := st.LoadNodeImageSettings(context.Background())
	if err != nil || ni2.Enabled != true || ni2.APIKey != "builtin-nodeimage-api-key" {
		t.Fatalf("LoadNodeImageSettings stored got (%+v, %v)", ni2, err)
	}
}

func TestLoadSettingsCacheCoherence(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	ctx := context.Background()
	if err := database.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(ctx); err != nil {
		t.Fatal(err)
	}

	st := NewStore(database, cfgStore)

	first, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Cache hit returns an equal, independent payload.
	second, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if second.ActivePresetID != first.ActivePresetID || len(second.Presets) != len(first.Presets) {
		t.Fatalf("cached load diverged: %+v vs %+v", second, first)
	}

	// Caller mutation must not corrupt the cache: seed a preset with provider
	// config via the write path (which also invalidates), then mutate the clone.
	seed := first.Clone()
	seed.Presets = append(seed.Presets, PresetRecord{
		ID:             "p-clone",
		Name:           "CloneProbe",
		APIURL:         "https://api.example.com",
		APIPath:        "/v1/images/generations",
		ProviderKind:   "async_json",
		ProviderConfig: map[string]any{"version": 2},
	})
	if err := st.ReplaceSettings(ctx, seed, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	cloneSource, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idx := -1
	for i := range cloneSource.Presets {
		if cloneSource.Presets[i].ID == "p-clone" {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("seeded preset missing from reload: %+v", cloneSource.Presets)
	}
	cloneSource.Presets[idx].Name = "mutated"
	cloneSource.Presets[idx].ProviderConfig["injected"] = true
	cloneSource.Presets = cloneSource.Presets[:0]
	after, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range after.Presets {
		if after.Presets[i].ID == "p-clone" {
			if after.Presets[i].Name == "mutated" || after.Presets[i].ProviderConfig["injected"] == true {
				t.Fatalf("cache corrupted by caller mutation: %+v", after.Presets[i])
			}
		}
	}
	if len(after.Presets) == 0 {
		t.Fatal("cache Presets corrupted by caller mutation")
	}

	// Write-path invalidation: SetSettingValue refreshes the cache.
	if err := st.SetSettingValue(ctx, WebhookURLKey, "https://hooks.example.invalid/written"); err != nil {
		t.Fatal(err)
	}
	fourth, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fourth.WebhookURL != "https://hooks.example.invalid/written" {
		t.Fatalf("expected invalidation after SetSettingValue, got %q", fourth.WebhookURL)
	}

	// Out-of-band invalidation helper.
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO settings_kv (key, value) VALUES ('webhook_url', 'https://hooks.example.invalid/oob')
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	st.InvalidateCachedSettings()
	fifth, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fifth.WebhookURL != "https://hooks.example.invalid/oob" {
		t.Fatalf("expected fresh webhook after out-of-band invalidation, got %q", fifth.WebhookURL)
	}

	// Config swap invalidates by identity.
	swapped := cfg.Clone()
	cfgStore.Swap(swapped)
	sixth, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sixth == nil {
		t.Fatal("expected settings after config swap")
	}
}

func TestLoadSettingsDeepCloneAndCancelIsolation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	ctx := context.Background()
	if err := database.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(ctx); err != nil {
		t.Fatal(err)
	}

	st := NewStore(database, cfgStore)
	base, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seed := base.Clone()
	seed.Presets = append(seed.Presets, PresetRecord{
		ID:           "p-deep",
		Name:         "DeepClone",
		APIURL:       "https://api.example.com",
		APIPath:      "/v1/images/generations",
		ProviderKind: "async_json",
		ProviderConfig: map[string]any{
			"version": 2,
			"nested": map[string]any{
				"key": "orig",
				"arr": []any{"a", map[string]any{"inner": "keep"}},
			},
		},
	})
	if err := st.ReplaceSettings(ctx, seed, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	loaded, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var providerConfig map[string]any
	for _, preset := range loaded.Presets {
		if preset.ID == "p-deep" {
			providerConfig = preset.ProviderConfig
			break
		}
	}
	if providerConfig == nil {
		t.Fatal("missing provider config for seeded preset p-deep")
	}
	nested := providerConfig["nested"].(map[string]any)
	nested["key"] = "mutated"
	arr := nested["arr"].([]any)
	arr[0] = "mutated"
	arr[1].(map[string]any)["inner"] = "mutated"

	reloaded, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range reloaded.Presets {
		if p.ID != "p-deep" {
			continue
		}
		n := p.ProviderConfig["nested"].(map[string]any)
		a := n["arr"].([]any)
		if n["key"] != "orig" || a[0] != "a" || a[1].(map[string]any)["inner"] != "keep" {
			t.Fatalf("nested ProviderConfig mutation leaked into cache: %+v", p.ProviderConfig)
		}
	}

	// Cancelling one caller sharing an in-flight LoadSettings must not fail sibling callers,
	// and an invalidation mid-load must prevent stale data from sticking in cache.
	st.InvalidateCachedSettings()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.LoadSettings(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for already-cancelled caller, got %v", err)
	}

	st.InvalidateCachedSettings()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cctx, ccancel := context.WithCancel(ctx)
			if idx == 0 {
				ccancel()
			} else {
				defer ccancel()
			}
			_, lerr := st.LoadSettings(cctx)
			if idx == 0 {
				if lerr != nil && !errors.Is(lerr, context.Canceled) {
					errs <- lerr
				}
				return
			}
			if lerr != nil {
				errs <- lerr
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for lerr := range errs {
		t.Fatalf("concurrent LoadSettings failed due to sibling cancel: %v", lerr)
	}
}

func BenchmarkLoadSettingsCached(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench.sqlite3")
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		default:
			return "", false
		}
	})
	if err != nil {
		b.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	ctx := context.Background()
	if err := database.EnsureSchema(ctx); err != nil {
		b.Fatal(err)
	}
	if err := database.HandshakeSchema(ctx); err != nil {
		b.Fatal(err)
	}
	st := NewStore(database, cfgStore)
	if _, err := st.LoadSettings(ctx); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := st.LoadSettings(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLoadSettingsUncachedDB(b *testing.B) {
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "bench.sqlite3")
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		default:
			return "", false
		}
	})
	if err != nil {
		b.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	ctx := context.Background()
	if err := database.EnsureSchema(ctx); err != nil {
		b.Fatal(err)
	}
	if err := database.HandshakeSchema(ctx); err != nil {
		b.Fatal(err)
	}
	st := NewStore(database, cfgStore)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := st.loadSettingsFromDB(ctx, cfg); err != nil {
			b.Fatal(err)
		}
	}
}
