package db

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

func seedPythonSchema(t *testing.T, dbPath string) {
	t.Helper()
	cfgStore := newTestConfigStore(t, dbPath)
	d, err := Open(cfgStore, observability.NewMetricsStore(16), slog.Default())
	if err != nil {
		t.Fatalf("Open for seed: %v", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema for seed: %v", err)
	}
}

func newTestConfigStore(t *testing.T, dbPath string) *config.Store {
	t.Helper()
	dir := filepath.Dir(dbPath)
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return dir, true
		case "DATABASE_FILE":
			return dbPath, true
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
	return config.NewStore(cfg)
}

func TestDBPragmasAndHandshake(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	seedPythonSchema(t, dbPath)

	cfgStore := newTestConfigStore(t, dbPath)
	metrics := observability.NewMetricsStore(100)
	d, err := Open(cfgStore, metrics, slog.Default())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	if err := d.HandshakeSchema(ctx); err != nil {
		t.Fatalf("HandshakeSchema: %v", err)
	}
	if !d.FTSAvailable() {
		t.Fatal("expected FTS5 to be available on Python-seeded schema")
	}

	// Verify read pool PRAGMAs
	err = d.Read(ctx, func(conn *sql.Conn) error {
		var fk, syncMode, cacheSize, tempStore, walAuto, queryOnly int
		var mmapSize int64
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cacheSize); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&tempStore); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA mmap_size").Scan(&mmapSize); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&walAuto); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil {
			return err
		}
		if fk != 1 || syncMode != 1 || cacheSize != -16384 || tempStore != 2 || mmapSize != 268435456 || walAuto != 1000 || queryOnly != 1 {
			t.Fatalf("unexpected read PRAGMAs: fk=%d sync=%d cache=%d temp=%d mmap=%d wal=%d ro=%d", fk, syncMode, cacheSize, tempStore, mmapSize, walAuto, queryOnly)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Read PRAGMAs: %v", err)
	}

	// Verify HandshakeSchema rejects version mismatch (43 or 45).
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = 44")
		return err
	}); err != nil {
		t.Fatalf("delete migration 44: %v", err)
	}
	if err := d.HandshakeSchema(ctx); err == nil {
		t.Fatal("expected HandshakeSchema to fail when version 44 is missing")
	}

	// Restore 44 and insert 45.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version, name, applied_at) VALUES (44, 'v44', '2026-01-01')"); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version, name, applied_at) VALUES (45, 'future', '2026-01-01')")
		return err
	}); err != nil {
		t.Fatalf("insert migration 45: %v", err)
	}
	if err := d.HandshakeSchema(ctx); err == nil {
		t.Fatal("expected HandshakeSchema to fail when version 45 is present")
	}
}

func TestDBBusyRetryAndSlowTxnWarning(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	seedPythonSchema(t, dbPath)

	cfgStore := newTestConfigStore(t, dbPath)
	cfg := cfgStore.Load().Clone()
	cfg.SQLiteBusyTimeoutMs = 15
	cfg.SQLITEBusyRetryAttempts = 4
	cfg.SQLiteBusyRetryBaseMs = 20
	cfg.SQLiteSlowTxnWarnMs = 10
	cfgStore.Swap(cfg)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	metrics := observability.NewMetricsStore(100)
	d, err := Open(cfgStore, metrics, logger)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()

	// Hold an external write lock briefly so WriteTx experiences SQLITE_BUSY and retries.
	extDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open extDB: %v", err)
	}
	defer func() { _ = extDB.Close() }()

	extConn, err := extDB.Conn(ctx)
	if err != nil {
		t.Fatalf("extConn: %v", err)
	}
	if _, err := extConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("ext BEGIN IMMEDIATE: %v", err)
	}

	// NoRetry should fail immediately while external lock is held.
	err = d.WriteTx(ctx, func(conn *sql.Conn) error {
		return nil
	}, WithNoRetry(), WithMetricName("no_retry_test"))
	if !IsSQLiteBusy(err) {
		t.Fatalf("expected busy error with WithNoRetry, got %v", err)
	}

	// Release lock after 50ms so retry succeeds.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = extConn.ExecContext(context.Background(), "COMMIT")
		_ = extConn.Close()
	}()

	err = d.WriteTx(ctx, func(conn *sql.Conn) error {
		time.Sleep(15 * time.Millisecond)
		_, err := conn.ExecContext(ctx, "INSERT OR REPLACE INTO settings_kv (key, value) VALUES ('k', 'v')")
		return err
	}, WithMetricName("slow_retry_test"))
	if err != nil {
		t.Fatalf("WriteTx retry failed: %v", err)
	}

	snap := metrics.Snapshot()
	if snap.Counters["sqlite.busy_retries"] < 1 {
		t.Fatalf("expected sqlite.busy_retries >= 1, got %d", snap.Counters["sqlite.busy_retries"])
	}
	if snap.Counters["sqlite.write_txn"] < 1 {
		t.Fatalf("expected sqlite.write_txn >= 1, got %d", snap.Counters["sqlite.write_txn"])
	}
	if !strings.Contains(logBuf.String(), "Slow SQLite write transaction") {
		t.Fatalf("expected slow transaction warning in log, got %s", logBuf.String())
	}

	// OptimizeIfDue executes once then throttles.
	ran, err := d.OptimizeIfDue(ctx)
	if err != nil || !ran {
		t.Fatalf("expected first OptimizeIfDue to run, got (%v, %v)", ran, err)
	}
	ran2, err := d.OptimizeIfDue(ctx)
	if err != nil || ran2 {
		t.Fatalf("expected second OptimizeIfDue to be throttled, got (%v, %v)", ran2, err)
	}
}

func TestSQLiteStmtCacheDSNAndLifecycle(t *testing.T) {
	t.Parallel()

	if got := sqliteDSNWithStmtCache("/tmp/app.sqlite3", 64); got != "/tmp/app.sqlite3?_stmt_cache_size=64" {
		t.Fatalf("sqliteDSNWithStmtCache plain = %q", got)
	}
	if got := sqliteDSNWithStmtCache("file:test.db?cache=shared", 64); got != "file:test.db?cache=shared&_stmt_cache_size=64" {
		t.Fatalf("sqliteDSNWithStmtCache query = %q", got)
	}
	if got := sqliteDSNWithStmtCache("file:test.db?_stmt_cache_size=12", 64); got != "file:test.db?_stmt_cache_size=12" {
		t.Fatalf("sqliteDSNWithStmtCache existing = %q", got)
	}

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "stmtcache.sqlite3")
	cfg, err := config.Load(func(k string) (string, bool) {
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
		t.Fatal(err)
	}
	d, err := Open(config.NewStore(cfg), observability.NewMetricsStore(16), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			_, err := conn.ExecContext(ctx, "INSERT OR REPLACE INTO settings_kv (key, value) VALUES (?, ?)", "stmt_key", fmt.Sprintf("v-%d", i))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var val string
		if err := d.Read(ctx, func(conn *sql.Conn) error {
			return conn.QueryRowContext(ctx, "SELECT value FROM settings_kv WHERE key = ?", "stmt_key").Scan(&val)
		}); err != nil {
			t.Fatal(err)
		}
		if val != fmt.Sprintf("v-%d", i) {
			t.Fatalf("val=%q want v-%d", val, i)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestWriteTxRollsBackOnPanic(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	seedPythonSchema(t, dbPath)

	cfgStore := newTestConfigStore(t, dbPath)
	d, err := Open(cfgStore, observability.NewMetricsStore(16), slog.Default())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "CREATE TABLE panic_probe (id INTEGER PRIMARY KEY, value TEXT NOT NULL)")
		return err
	}); err != nil {
		t.Fatalf("seed probe table: %v", err)
	}

	panicked := func() (p any) {
		defer func() { p = recover() }()
		_ = d.WriteTx(ctx, func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, "INSERT INTO panic_probe (value) VALUES ('leaked')"); err != nil {
				return err
			}
			panic("boom")
		})
		return nil
	}()
	if panicked != "boom" {
		t.Fatalf("expected panic to propagate to caller, got %v", panicked)
	}

	// The write pool recycles a single connection and go-sqlite3 does not
	// reset transaction state on Close, so an un-rolled-back transaction
	// would make every later write fail with "cannot start a transaction
	// within a transaction".
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO panic_probe (value) VALUES ('after-panic')")
		return err
	}); err != nil {
		t.Fatalf("write after panic (transaction state leaked on pooled conn): %v", err)
	}

	var leaked int
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM panic_probe WHERE value = 'leaked'").Scan(&leaked)
	}); err != nil {
		t.Fatalf("count leaked rows: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("panicked transaction leaked %d rows", leaked)
	}
}

func TestBestEffortWriteTxRollsBackOnPanic(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	seedPythonSchema(t, dbPath)

	cfgStore := newTestConfigStore(t, dbPath)
	d, err := Open(cfgStore, observability.NewMetricsStore(16), slog.Default())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "CREATE TABLE panic_probe_be (id INTEGER PRIMARY KEY, value TEXT NOT NULL)")
		return err
	}); err != nil {
		t.Fatalf("seed probe table: %v", err)
	}

	panicked := func() (p any) {
		defer func() { p = recover() }()
		_ = d.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, "INSERT INTO panic_probe_be (value) VALUES ('leaked')"); err != nil {
				return err
			}
			panic("boom-best-effort")
		})
		return nil
	}()
	if panicked != "boom-best-effort" {
		t.Fatalf("expected panic to propagate to caller, got %v", panicked)
	}

	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO panic_probe_be (value) VALUES ('after-panic')")
		return err
	}); err != nil {
		t.Fatalf("write after panic (transaction state leaked on pooled conn): %v", err)
	}

	var leaked int
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM panic_probe_be WHERE value = 'leaked'").Scan(&leaked)
	}); err != nil {
		t.Fatalf("count leaked rows: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("panicked transaction leaked %d rows", leaked)
	}
}
