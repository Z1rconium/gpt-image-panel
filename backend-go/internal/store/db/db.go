package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/mattn/go-sqlite3"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

type sqliteConnector struct {
	dsn     string
	driver  *sqlite3.SQLiteDriver
	initSQL []string

	// gen counts successful physical Connects. Per-connection PRAGMA
	// caches compare it to detect pool rebuilds instead of re-running the
	// PRAGMA on every use.
	gen atomic.Int64
}

func (c *sqliteConnector) currentGeneration() int64 {
	return c.gen.Load()
}

func (c *sqliteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if execer, ok := conn.(driver.ExecerContext); ok {
		for _, stmt := range c.initSQL {
			if _, err := execer.ExecContext(ctx, stmt, nil); err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("init pragma %q: %w", stmt, err)
			}
		}
	}
	c.gen.Add(1)
	return conn, nil
}

func (c *sqliteConnector) Driver() driver.Driver {
	return c.driver
}

// DB manages a read connection pool and a serialized single write connection to SQLite.
type DB struct {
	readPool       *sql.DB
	writeDB        *sql.DB
	writeConnector *sqliteConnector
	// writePermit is the capacity-1 write admission gate. Unlike a mutex it can
	// be awaited with cancellation (see acquireWritePermit), so a queued writer
	// whose deadline expires returns instead of blocking behind a long
	// transaction holder. Holding it also guards lastWriteGen/lastWriteBusyMs.
	writePermit      chan struct{}
	lastWriteGen     int64
	lastWriteBusyMs  int
	cfgStore         *config.Store
	metrics          *observability.MetricsStore
	logger           *slog.Logger
	ftsAvailable     atomic.Bool
	lastOptimizeUnix atomic.Int64
}

func sanitizeTempStore(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "FILE":
		return "FILE"
	case "DEFAULT":
		return "DEFAULT"
	default:
		return "MEMORY"
	}
}

// buildPragmas assembles the per-connection PRAGMA preamble applied whenever a
// new physical SQLite connection is opened (including pool rebuilds).
//
// Memory note for operators: `cache_size = -N` sets a per-connection page
// cache of N KiB. Total steady-state memory is therefore roughly
//
//	cacheKB * (readConns + 1)   where readConns = max(4, DBExecutorWorkers)
//
// so raising SQLiteCacheSizeMB or DBExecutorWorkers multiplies the footprint
// linearly. PRAGMAs are only applied when a connection is created, so changing
// SQLiteCacheSizeMB, SQLiteMmapSizeMB or SQLiteTempStore requires a process
// restart to take effect on existing pooled connections.
func buildPragmas(cfg *config.Config, readOnly bool) []string {
	cacheKB := max(1, cfg.SQLiteCacheSizeMB) * 1024
	mmapBytes := int64(max(0, cfg.SQLiteMmapSizeMB)) * 1024 * 1024
	walPages := max(0, cfg.SQLiteWalAutocheckpointPages)
	busyMs := max(1, cfg.SQLiteBusyTimeoutMs)
	tempStore := sanitizeTempStore(cfg.SQLiteTempStore)

	pragmas := []string{
		"PRAGMA foreign_keys = ON",
		fmt.Sprintf("PRAGMA busy_timeout = %d", busyMs),
		"PRAGMA synchronous = NORMAL",
		fmt.Sprintf("PRAGMA cache_size = -%d", cacheKB),
		fmt.Sprintf("PRAGMA temp_store = %s", tempStore),
		fmt.Sprintf("PRAGMA mmap_size = %d", mmapBytes),
		fmt.Sprintf("PRAGMA wal_autocheckpoint = %d", walPages),
	}
	if readOnly {
		pragmas = append(pragmas, "PRAGMA query_only = ON")
	}
	return pragmas
}

func sqliteDSNWithStmtCache(dbFile string, cacheSize int) string {
	if cacheSize <= 0 || strings.Contains(dbFile, "_stmt_cache_size=") {
		return dbFile
	}
	sep := "?"
	if strings.Contains(dbFile, "?") {
		sep = "&"
	}
	return fmt.Sprintf("%s%s_stmt_cache_size=%d", dbFile, sep, cacheSize)
}

// Open opens read and write SQLite pools configured identically to Python's _open_connection.
func Open(cfgStore *config.Store, metrics *observability.MetricsStore, logger *slog.Logger) (*DB, error) {
	if cfgStore == nil {
		return nil, fmt.Errorf("cfgStore is required")
	}
	cfg := cfgStore.Load()
	dbFile := cfg.DatabaseFile
	if dbFile == "" {
		return nil, fmt.Errorf("DATABASE_FILE is empty")
	}
	if err := os.MkdirAll(filepath.Dir(dbFile), 0o700); err != nil {
		return nil, fmt.Errorf("create database parent dir: %w", err)
	}

	drv := &sqlite3.SQLiteDriver{}
	dsn := sqliteDSNWithStmtCache(dbFile, 64)
	readConn := &sqliteConnector{
		dsn:     dsn,
		driver:  drv,
		initSQL: buildPragmas(cfg, true),
	}
	writeConn := &sqliteConnector{
		dsn:     dsn,
		driver:  drv,
		initSQL: buildPragmas(cfg, false),
	}

	readPool := sql.OpenDB(readConn)
	readConns := max(4, cfg.DBExecutorWorkers)
	readPool.SetMaxOpenConns(readConns)
	readPool.SetMaxIdleConns(readConns)

	writeDB := sql.OpenDB(writeConn)
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	d := &DB{
		readPool:       readPool,
		writeDB:        writeDB,
		writeConnector: writeConn,
		writePermit:    make(chan struct{}, 1),
		cfgStore:       cfgStore,
		metrics:        metrics,
		logger:         logger,
	}
	return d, nil
}

// Close closes both read and write SQLite pools.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var firstErr error
	if d.readPool != nil {
		if err := d.readPool.Close(); err != nil {
			firstErr = err
		}
	}
	if d.writeDB != nil {
		if err := d.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// FTSAvailable reports whether gallery_entries_fts FTS5 table is present and usable.
func (d *DB) FTSAvailable() bool {
	if d == nil {
		return false
	}
	return d.ftsAvailable.Load()
}

// DatabaseFile returns the configured SQLite file path.
func (d *DB) DatabaseFile() string {
	if d == nil || d.cfgStore == nil {
		return ""
	}
	return d.cfgStore.Load().DatabaseFile
}

// Config returns the current immutable Config snapshot.
func (d *DB) Config() *config.Config {
	if d == nil || d.cfgStore == nil {
		return nil
	}
	return d.cfgStore.Load()
}
