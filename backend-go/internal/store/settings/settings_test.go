package settings

import (
	"context"
	"database/sql"
	"path/filepath"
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
		if _, err := st.loadSettingsFromDB(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
