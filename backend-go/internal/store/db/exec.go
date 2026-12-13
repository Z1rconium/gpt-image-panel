package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

type runConfig struct {
	critical   bool
	noRetry    bool
	metricName string
}

// RunOption configures Read or WriteTx execution behavior.
type RunOption func(*runConfig)

// WithCritical selects the larger critical busy budget (2000ms x 6 attempts).
func WithCritical() RunOption {
	return func(c *runConfig) {
		c.critical = true
	}
}

// WithNoRetry disables busy/locked retries for polling or best-effort paths.
func WithNoRetry() RunOption {
	return func(c *runConfig) {
		c.noRetry = true
	}
}

// WithMetricName tags slow-transaction logs and db.<label> metrics.
func WithMetricName(name string) RunOption {
	return func(c *runConfig) {
		c.metricName = name
	}
}

// IsSQLiteBusy reports whether err is a SQLite BUSY or LOCKED error.
func IsSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		if sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	// Restrict the string fallback to the canonical SQLite lock/busy
	// phrases: unrelated "resource busy" errors (network, fs layers) must
	// not be classified as transient SQLite contention and retried.
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func resolveBusyPolicy(cfg *config.Config, critical, noRetry bool) (int, int) {
	if critical {
		attempts := cfg.SQLiteCriticalBusyRetryAttempts
		if noRetry {
			attempts = 0
		}
		return max(1, cfg.SQLiteCriticalBusyTimeoutMs), max(0, attempts)
	}
	attempts := cfg.SQLITEBusyRetryAttempts
	if noRetry {
		attempts = 0
	}
	return max(1, cfg.SQLiteBusyTimeoutMs), max(0, attempts)
}

func retryDelay(baseMs, attempt int) time.Duration {
	base := float64(max(1, baseMs)) / 1000.0
	jitter := 0.75 + rand.Float64()*0.5
	secs := base * math.Pow(2, float64(attempt)) * jitter
	return time.Duration(secs * float64(time.Second))
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Read executes fn against a read-only pooled connection with busy/locked retry policy.
// On SQLITE_BUSY/LOCKED the whole fn may be re-invoked after a backoff sleep, so
// fn must be idempotent: reset any accumulator state it appends to instead of
// accumulating across retries.
func (d *DB) Read(ctx context.Context, fn func(conn *sql.Conn) error, opts ...RunOption) error {
	if d == nil || d.readPool == nil {
		return errors.New("database is not open")
	}
	var rc runConfig
	for _, opt := range opts {
		opt(&rc)
	}
	cfg := d.cfgStore.Load()
	busyMs, attempts := resolveBusyPolicy(cfg, rc.critical, rc.noRetry)
	label := rc.metricName
	if label == "" {
		label = "read"
	}

	for attempt := 0; attempt <= attempts; attempt++ {
		started := time.Now()
		err := d.readOnce(ctx, cfg, busyMs, fn)
		if d.metrics != nil {
			d.metrics.ObserveMs("db."+label, float64(time.Since(started).Nanoseconds())/1e6)
		}
		if err == nil {
			return nil
		}
		if IsSQLiteBusy(err) && d.metrics != nil {
			d.metrics.Increment("sqlite.busy", 1)
		}
		if !IsSQLiteBusy(err) || attempt >= attempts {
			return err
		}
		if d.metrics != nil {
			d.metrics.Increment("sqlite.busy_retries", 1)
		}
		if sleepErr := sleepWithContext(ctx, retryDelay(cfg.SQLiteBusyRetryBaseMs, attempt)); sleepErr != nil {
			return sleepErr
		}
	}
	return nil
}

func (d *DB) readOnce(ctx context.Context, cfg *config.Config, busyMs int, fn func(conn *sql.Conn) error) error {
	conn, err := d.readPool.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	defaultBusy := max(1, cfg.SQLiteBusyTimeoutMs)
	if busyMs != defaultBusy {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", busyMs)); err != nil {
			return err
		}
		defer func() {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA busy_timeout = %d", defaultBusy))
		}()
	}
	return fn(conn)
}

// WriteTx executes fn inside a serialized BEGIN IMMEDIATE transaction on the single write connection.
func (d *DB) WriteTx(ctx context.Context, fn func(conn *sql.Conn) error, opts ...RunOption) error {
	if d == nil || d.writeDB == nil {
		return errors.New("database is not open")
	}
	var rc runConfig
	for _, opt := range opts {
		opt(&rc)
	}
	cfg := d.cfgStore.Load()
	busyMs, attempts := resolveBusyPolicy(cfg, rc.critical, rc.noRetry)
	label := rc.metricName
	if label == "" {
		label = "write"
	}

	for attempt := 0; attempt <= attempts; attempt++ {
		started := time.Now()
		err := d.writeTxOnce(ctx, cfg, busyMs, label, fn)
		if d.metrics != nil {
			d.metrics.ObserveMs("db."+label, float64(time.Since(started).Nanoseconds())/1e6)
		}
		if err == nil {
			return nil
		}
		if !IsSQLiteBusy(err) || attempt >= attempts {
			return err
		}
		if d.metrics != nil {
			d.metrics.Increment("sqlite.busy_retries", 1)
		}
		if sleepErr := sleepWithContext(ctx, retryDelay(cfg.SQLiteBusyRetryBaseMs, attempt)); sleepErr != nil {
			return sleepErr
		}
	}
	return nil
}

func (d *DB) writeTxOnce(
	ctx context.Context,
	cfg *config.Config,
	busyMs int,
	label string,
	fn func(conn *sql.Conn) error,
) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	conn, err := d.writeDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	// busy_timeout is per physical connection. The connector's generation
	// counter detects pool rebuilds (the old flag-less cache assumed the
	// write connection was never recreated), so the PRAGMA only runs when
	// the physical connection or the target value actually changed.
	if gen := d.writeConnector.currentGeneration(); gen != d.lastWriteGen || busyMs != d.lastWriteBusyMs {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", busyMs)); err != nil {
			return err
		}
		d.lastWriteGen, d.lastWriteBusyMs = gen, busyMs
	}

	beginStarted := time.Now()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		if d.metrics != nil {
			d.metrics.ObserveMs("sqlite.write_lock_wait_ms", float64(time.Since(beginStarted).Nanoseconds())/1e6)
			if IsSQLiteBusy(err) {
				d.metrics.Increment("sqlite.busy", 1)
			}
		}
		return err
	}
	if d.metrics != nil {
		d.metrics.ObserveMs("sqlite.write_lock_wait_ms", float64(time.Since(beginStarted).Nanoseconds())/1e6)
	}

	// A panic inside fn must not leave the transaction open: the write pool
	// is a single recycled connection and go-sqlite3 does not reset
	// transaction state on Close, so an abandoned BEGIN would fail every
	// later write with "cannot start a transaction within a transaction".
	defer func() {
		if r := recover(); r != nil {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
			panic(r)
		}
	}()

	observeHold := func() {
		holdMs := float64(time.Since(beginStarted).Nanoseconds()) / 1e6
		if d.metrics != nil {
			d.metrics.ObserveMs("sqlite.write_txn_hold_ms", holdMs)
		}
		if holdMs >= float64(cfg.SQLiteSlowTxnWarnMs) && d.logger != nil {
			d.logger.Warn("Slow SQLite write transaction",
				slog.Float64("held_ms", holdMs),
				slog.String("label", label),
			)
		}
	}

	if err := fn(conn); err != nil {
		if IsSQLiteBusy(err) && d.metrics != nil {
			d.metrics.Increment("sqlite.busy", 1)
		}
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		observeHold()
		return err
	}

	if _, err := conn.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		if IsSQLiteBusy(err) && d.metrics != nil {
			d.metrics.Increment("sqlite.busy", 1)
		}
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		observeHold()
		return err
	}
	if d.metrics != nil {
		d.metrics.Increment("sqlite.write_txn", 1)
	}
	observeHold()
	return nil
}

// BestEffortWriteTx attempts a non-blocking BEGIN IMMEDIATE (busy_timeout=0) and silently ignores busy/locked errors.
func (d *DB) BestEffortWriteTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	if d == nil || d.writeDB == nil {
		return nil
	}
	if !d.writeMu.TryLock() {
		return nil
	}
	defer d.writeMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	conn, err := d.writeDB.Conn(ctx)
	if err != nil {
		return nil
	}
	defer func() { _ = conn.Close() }()

	// Same per-connection caveat as writeTxOnce: reset busy_timeout only
	// when the cached (generation, value) pair does not already describe
	// this connection.
	if gen := d.writeConnector.currentGeneration(); gen != d.lastWriteGen || d.lastWriteBusyMs != 0 {
		if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
			return nil
		}
		d.lastWriteGen, d.lastWriteBusyMs = gen, 0
	}

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil
	}
	// See writeTxOnce: a panic in fn must not strand the single write
	// connection inside an un-rolled-back transaction.
	defer func() {
		if r := recover(); r != nil {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
			panic(r)
		}
	}()
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		if IsSQLiteBusy(err) {
			return nil
		}
		return err
	}
	if _, err := conn.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		if IsSQLiteBusy(err) {
			return nil
		}
		return err
	}
	return nil
}

// OptimizeIfDue runs PRAGMA optimize at most once per SQLiteOptimizeIntervalSeconds.
func (d *DB) OptimizeIfDue(ctx context.Context) (bool, error) {
	if d == nil || d.writeDB == nil {
		return false, nil
	}
	intervalSecs := int64(max(1, d.cfgStore.Load().SQLiteOptimizeIntervalSeconds))
	nowUnix := time.Now().Unix()
	last := d.lastOptimizeUnix.Load()
	if nowUnix-last < intervalSecs {
		return false, nil
	}
	if !d.lastOptimizeUnix.CompareAndSwap(last, nowUnix) {
		return false, nil
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	conn, err := d.writeDB.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "PRAGMA optimize"); err != nil {
		return false, err
	}
	if d.FTSAvailable() {
		_, _ = conn.ExecContext(ctx, `INSERT INTO gallery_entries_fts(gallery_entries_fts, rank) VALUES('merge', 16)`)
	}
	return true, nil
}
