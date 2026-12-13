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

// acquireWritePermit takes the capacity-1 write admission permit. It checks
// ctx before waiting, selects on ctx.Done() while waiting, and re-checks after
// acquisition, so a queued writer whose deadline expired while it sat first in
// line returns here instead of entering its transaction callback. Callers must
// pair the call with releaseWritePermit.
func (d *DB) acquireWritePermit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case d.writePermit <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-d.writePermit
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// tryAcquireWritePermit reports whether the write permit was free, without
// queueing. Best-effort writers skip instead of waiting when it is held.
func (d *DB) tryAcquireWritePermit() bool {
	select {
	case d.writePermit <- struct{}{}:
		return true
	default:
		return false
	}
}

// releaseWritePermit hands the write permit back. It must be called exactly
// once per successful acquisition.
func (d *DB) releaseWritePermit() {
	<-d.writePermit
}

func (d *DB) observeMs(name string, started time.Time) {
	if d.metrics != nil {
		d.metrics.ObserveMs(name, float64(time.Since(started).Nanoseconds())/1e6)
	}
}

func (d *DB) incMetric(name string, n int64) {
	if d.metrics != nil && n > 0 {
		d.metrics.Increment(name, n)
	}
}

// retryBudgetLeft reports whether ctx still has room for one more attempt:
// the backoff sleep plus one full busy-timeout window. Retrying into an
// expired deadline would only delay the caller's own failure, and would let a
// discardable maintenance write consume the retry window a critical write
// behind it needs.
func retryBudgetLeft(ctx context.Context, busyMs int, delay time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(deadline) >= delay+time.Duration(busyMs)*time.Millisecond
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
//
// Admission goes through the capacity-1 write permit: a queued writer waits
// with cancellation, so a caller whose deadline expires while it sits behind a
// long transaction holder returns without ever entering fn.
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

	requestStarted := time.Now()
	defer d.observeMs("sqlite.write_request_wait_ms", requestStarted)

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
		d.incMetric("sqlite.busy_retries", 1)
		d.incMetric("sqlite.write_retries", 1)
		delay := retryDelay(cfg.SQLiteBusyRetryBaseMs, attempt)
		// The permit is released during the backoff sleep (writeTxOnce scope),
		// so a critical write behind a retrying maintenance write can slip in
		// here instead of waiting for the whole retry cycle.
		if !retryBudgetLeft(ctx, busyMs, delay) {
			return err
		}
		if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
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
	permitStarted := time.Now()
	if err := d.acquireWritePermit(ctx); err != nil {
		d.observeMs("sqlite.write_permit_wait_ms", permitStarted)
		return err
	}
	d.observeMs("sqlite.write_permit_wait_ms", permitStarted)
	// Registered before the connection is taken so the pooled connection is
	// returned before the next queued writer starts on it.
	defer d.releaseWritePermit()

	connStarted := time.Now()
	conn, err := d.writeDB.Conn(ctx)
	if err != nil {
		d.observeMs("sqlite.write_conn_wait_ms", connStarted)
		return err
	}
	d.observeMs("sqlite.write_conn_wait_ms", connStarted)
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
		d.observeBeginLockWait(beginStarted)
		if d.metrics != nil && IsSQLiteBusy(err) {
			d.metrics.Increment("sqlite.busy", 1)
		}
		return err
	}
	d.observeBeginLockWait(beginStarted)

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

	// The hold covers the true lock-hold time: BEGIN has already succeeded,
	// so the database write lock is held from here until COMMIT/ROLLBACK
	// ends. The BEGIN lock wait itself is sqlite.write_begin_lock_wait_ms.
	holdStarted := time.Now()

	observeHold := func() {
		holdMs := float64(time.Since(holdStarted).Nanoseconds()) / 1e6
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

	bodyStarted := time.Now()
	if err := fn(conn); err != nil {
		d.observeMs("sqlite.write_txn_body_ms", bodyStarted)
		if d.metrics != nil && IsSQLiteBusy(err) {
			d.metrics.Increment("sqlite.busy", 1)
		}
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		observeHold()
		return err
	}
	d.observeMs("sqlite.write_txn_body_ms", bodyStarted)

	commitStarted := time.Now()
	_, err = conn.ExecContext(context.WithoutCancel(ctx), "COMMIT")
	d.observeMs("sqlite.write_commit_ms", commitStarted)
	if err != nil {
		if d.metrics != nil && IsSQLiteBusy(err) {
			d.metrics.Increment("sqlite.busy", 1)
		}
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		observeHold()
		return err
	}
	d.incMetric("sqlite.write_txn", 1)
	observeHold()
	return nil
}

// observeBeginLockWait records the BEGIN IMMEDIATE wait under both the stage
// name and the legacy sqlite.write_lock_wait_ms name.
func (d *DB) observeBeginLockWait(beginStarted time.Time) {
	d.observeMs("sqlite.write_begin_lock_wait_ms", beginStarted)
	d.observeMs("sqlite.write_lock_wait_ms", beginStarted)
}

// BestEffortWriteTx attempts a non-blocking BEGIN IMMEDIATE (busy_timeout=0) and silently ignores busy/locked errors.
func (d *DB) BestEffortWriteTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	if d == nil || d.writeDB == nil {
		return nil
	}
	// Non-blocking admission policy: when the write permit is held the
	// caller's update is skippable, so it never queues behind a running txn.
	if !d.tryAcquireWritePermit() {
		d.incMetric("sqlite.write_best_effort_fallbacks", 1)
		return nil
	}
	defer d.releaseWritePermit()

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
		d.incMetric("sqlite.write_best_effort_fallbacks", 1)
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
			d.incMetric("sqlite.write_best_effort_fallbacks", 1)
			return nil
		}
		return err
	}
	if _, err := conn.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		if IsSQLiteBusy(err) {
			d.incMetric("sqlite.write_best_effort_fallbacks", 1)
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

	// Blocking admission like EnsureSchema: the optimize pass waits its turn
	// behind the running writer, but stays cancellable through the permit.
	if err := d.acquireWritePermit(ctx); err != nil {
		return false, err
	}
	defer d.releaseWritePermit()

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
