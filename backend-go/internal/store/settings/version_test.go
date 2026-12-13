package settings

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// openSettingsDB opens one SQLite pool pair on dbPath (callers open several on
// the same file to simulate independent instances).
func openSettingsDB(t *testing.T, dbPath string) *db.DB {
	t.Helper()
	dir := dbPath[:len(dbPath)-len("app.sqlite3")]
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return dir, true
		case "DATABASE_FILE":
			return dbPath, true
		case "IMAGES_DIR":
			return dir + "images", true
		case "THUMBNAILS_DIR":
			return dir + "thumbs", true
		case "MASKS_DIR":
			return dir + "masks", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	database, err := db.Open(config.NewStore(cfg), observability.NewMetricsStore(16), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

// TestSettingsVersionCrossInstanceConvergence reproduces the P1-4 multi-instance
// scenario: two independent pools on one SQLite file. Instance A caches a read,
// instance B writes, and A must converge to B's write within the staleness
// bound instead of serving the stale cache forever.
func TestSettingsVersionCrossInstanceConvergence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "app.sqlite3")
	dbA := openSettingsDB(t, dbPath)
	dbB := openSettingsDB(t, dbPath)
	if err := dbA.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	cfg, err := config.Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	storeA := NewStore(dbA, config.NewStore(cfg))
	storeB := NewStore(dbB, config.NewStore(cfg.Clone()))

	first, err := storeA.LoadSettings(ctx)
	if err != nil {
		t.Fatalf("initial LoadSettings: %v", err)
	}
	if first.WebhookURL != "" {
		t.Fatalf("expected empty webhook before the write, got %q", first.WebhookURL)
	}

	// Instance B writes through its own pool; the trigger bumps the persisted
	// version in the same transaction.
	if err := storeB.SetSettingValue(ctx, WebhookURLKey, "https://b.example.invalid/hook-1"); err != nil {
		t.Fatalf("SetSettingValue via B: %v", err)
	}

	// An ordinary cached read converges within the poll-interval bound (~2s).
	dbDeadline := time.Now().Add(6 * time.Second)
	for {
		got, err := storeA.LoadSettings(ctx)
		if err != nil {
			t.Fatalf("LoadSettings: %v", err)
		}
		if got.WebhookURL == "https://b.example.invalid/hook-1" {
			break
		}
		if time.Now().After(dbDeadline) {
			t.Fatalf("ordinary read did not converge within staleness bound: %q", got.WebhookURL)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// A second cross-instance write must be visible to a critical read
	// immediately, without waiting for the next poll tick.
	if err := storeB.SetSettingValue(ctx, WebhookURLKey, "https://b.example.invalid/hook-2"); err != nil {
		t.Fatalf("SetSettingValue via B: %v", err)
	}
	verified, err := storeA.LoadSettingsVerified(ctx)
	if err != nil {
		t.Fatalf("LoadSettingsVerified: %v", err)
	}
	if verified.WebhookURL != "https://b.example.invalid/hook-2" {
		t.Fatalf("verified read did not observe cross-instance write: %q", verified.WebhookURL)
	}

	// Preset writes through api_presets bump the version too.
	before, err := storeA.readSettingsVersion(ctx, false)
	if err != nil {
		t.Fatalf("readSettingsVersion: %v", err)
	}
	payload := first.Clone()
	payload.Presets = append(payload.Presets, PresetRecord{
		ID:      "p-cross",
		Name:    "CrossInstance",
		APIURL:  "https://api.example.invalid",
		APIPath: "/v1/images/generations",
	})
	if err := storeB.ReplaceSettings(ctx, payload, time.Now().UTC()); err != nil {
		t.Fatalf("ReplaceSettings via B: %v", err)
	}
	after, err := storeA.readSettingsVersion(ctx, false)
	if err != nil {
		t.Fatalf("readSettingsVersion: %v", err)
	}
	if after <= before {
		t.Fatalf("ReplaceSettings did not bump settings version: %d -> %d", before, after)
	}
	verifiedAfterPresets, err := storeA.LoadSettingsVerified(ctx)
	if err != nil {
		t.Fatalf("LoadSettingsVerified: %v", err)
	}
	found := false
	for _, p := range verifiedAfterPresets.Presets {
		if p.ID == "p-cross" {
			found = true
		}
	}
	if !found {
		t.Fatal("preset written by B not visible through A")
	}
}

// TestSettingsVersionBumpTransactional proves the version bump is part of the
// settings write transaction: a rolled-back write leaves both the row and the
// version untouched, while a committed write advances the version.
func TestSettingsVersionBumpTransactional(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "app.sqlite3")
	database := openSettingsDB(t, dbPath)
	if err := database.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	cfg, err := config.Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	store := NewStore(database, config.NewStore(cfg))

	v0, err := store.readSettingsVersion(ctx, false)
	if err != nil {
		t.Fatalf("readSettingsVersion: %v", err)
	}

	// A write transaction that fails after touching settings_kv must roll the
	// version bump back together with the row.
	boom := errors.New("boom")
	err = database.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `INSERT INTO settings_kv (key, value) VALUES ('rollback_probe', 'x')
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`); err != nil {
			return err
		}
		return boom
	})
	if err == nil {
		t.Fatal("expected the failing transaction to return an error")
	}
	v1, err := store.readSettingsVersion(ctx, false)
	if err != nil {
		t.Fatalf("readSettingsVersion after rollback: %v", err)
	}
	if v1 != v0 {
		t.Fatalf("rolled-back write changed the settings version: %d -> %d", v0, v1)
	}
	var probe string
	err = database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT value FROM settings_kv WHERE key = 'rollback_probe'`).Scan(&probe)
	})
	if err == nil {
		t.Fatalf("rolled-back settings row is still visible: %q", probe)
	}

	// A committed write advances the version by exactly one.
	if err := store.SetSettingValue(ctx, WebhookURLKey, "https://hooks.example.invalid/tx"); err != nil {
		t.Fatalf("SetSettingValue: %v", err)
	}
	v2, err := store.readSettingsVersion(ctx, false)
	if err != nil {
		t.Fatalf("readSettingsVersion after commit: %v", err)
	}
	if v2 != v1+1 {
		t.Fatalf("committed write did not bump the version exactly once: %d -> %d", v1, v2)
	}
}

// TestSettingsVersionCheckFailureSemantics pins the failure behavior when the
// version check itself errors: critical readers fail closed, ordinary readers
// may serve the cached payload only inside the stale-serve window.
func TestSettingsVersionCheckFailureSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "app.sqlite3")
	database := openSettingsDB(t, dbPath)
	if err := database.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	cfg, err := config.Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	store := NewStore(database, config.NewStore(cfg))
	// Force the version poll to be due on every read; the stale-serve window
	// keeps its real default first.
	store.pollInterval = 0

	if err := store.SetSettingValue(ctx, WebhookURLKey, "https://hooks.example.invalid/fail"); err != nil {
		t.Fatalf("SetSettingValue: %v", err)
	}
	cached, err := store.LoadSettings(ctx)
	if err != nil {
		t.Fatalf("LoadSettings: %v", err)
	}

	// With the database closed the version can no longer be verified.
	if err := database.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := store.LoadSettingsVerified(ctx); err == nil {
		t.Fatal("critical read must fail closed when the version check errors")
	}

	// Ordinary reads tolerate the failure inside the stale-serve window...
	got, err := store.LoadSettings(ctx)
	if err != nil {
		t.Fatalf("ordinary read inside stale window: %v", err)
	}
	if got.WebhookURL != cached.WebhookURL {
		t.Fatalf("ordinary read inside stale window diverged: %q vs %q", got.WebhookURL, cached.WebhookURL)
	}

	// ...and stop serving stale data once the window is exhausted.
	store.staleServeWindow = -time.Nanosecond
	if _, err := store.LoadSettings(ctx); err == nil {
		t.Fatal("ordinary read must fail once the stale-serve window is exhausted")
	}
}

// TestSettingsCacheDisabledRollbackSwitch pins the GO_SETTINGS_CACHE_DISABLED
// rollback path: reads go through to SQLite on every call and no cached
// fallback is served when the database goes away.
func TestSettingsCacheDisabledRollbackSwitch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "app.sqlite3")
	database := openSettingsDB(t, dbPath)
	if err := database.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	cfg, err := config.Load(func(k string) (string, bool) {
		if k == "GO_SETTINGS_CACHE_DISABLED" {
			return "true", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if !cfg.GoSettingsCacheDisabled {
		t.Fatal("expected GO_SETTINGS_CACHE_DISABLED=true to be parsed")
	}
	store := NewStore(database, config.NewStore(cfg))

	if err := store.SetSettingValue(ctx, WebhookURLKey, "https://hooks.example.invalid/nocache"); err != nil {
		t.Fatalf("SetSettingValue: %v", err)
	}
	got, err := store.LoadSettings(ctx)
	if err != nil {
		t.Fatalf("LoadSettings with cache disabled: %v", err)
	}
	if got.WebhookURL != "https://hooks.example.invalid/nocache" {
		t.Fatalf("read-through load diverged: %q", got.WebhookURL)
	}

	// Out-of-band write is observed on the very next read (no cache in between).
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO settings_kv (key, value) VALUES ('webhook_url', 'https://hooks.example.invalid/oob')
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`)
		return err
	}); err != nil {
		t.Fatalf("out-of-band write: %v", err)
	}
	got, err = store.LoadSettings(ctx)
	if err != nil {
		t.Fatalf("LoadSettings after out-of-band write: %v", err)
	}
	if got.WebhookURL != "https://hooks.example.invalid/oob" {
		t.Fatalf("cache disabled but stale value served: %q", got.WebhookURL)
	}

	// With the database gone there is no cached fallback to serve.
	if err := database.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := store.LoadSettings(ctx); err == nil {
		t.Fatal("cache disabled: read must fail with the database unavailable")
	}
}
