package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

func openPermitTestDB(t *testing.T, maxSamples int) (*DB, *observability.MetricsStore) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "app.sqlite3")
	seedPythonSchema(t, dbPath)
	metrics := observability.NewMetricsStore(maxSamples)
	d, err := Open(newTestConfigStore(t, dbPath), metrics, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, metrics
}

// TestWriteTxQueuedDeadlineWriterSkipsCallback reproduces the P1-8 write wait:
// while a long transaction holds the write permit, a queued writer with a 15ms
// deadline must return within 50ms without ever entering its callback.
func TestWriteTxQueuedDeadlineWriterSkipsCallback(t *testing.T) {
	t.Parallel()
	d, _ := openPermitTestDB(t, 64)
	ctx := context.Background()

	release := make(chan struct{})
	holderEntered := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- d.WriteTx(ctx, func(conn *sql.Conn) error {
			close(holderEntered)
			<-release
			return nil
		})
	}()
	<-holderEntered
	var releaseOnce sync.Once
	releaseHolder := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseHolder()

	type queuedResult struct {
		elapsed time.Duration
		err     error
	}
	fnCalled := atomic.Bool{}
	results := make(chan queuedResult, 1)
	go func() {
		wctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := d.WriteTx(wctx, func(conn *sql.Conn) error {
			fnCalled.Store(true)
			return nil
		})
		results <- queuedResult{elapsed: time.Since(start), err: err}
	}()

	select {
	case res := <-results:
		if !errors.Is(res.err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded for the queued writer, got %v", res.err)
		}
		if res.elapsed >= 50*time.Millisecond {
			t.Fatalf("queued 15ms-deadline writer returned after %v, want < 50ms", res.elapsed)
		}
		if fnCalled.Load() {
			t.Fatal("queued writer must not enter its callback")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued writer did not return in time")
	}

	// The holder must still finish cleanly once released.
	releaseHolder()
	if err := <-holderDone; err != nil {
		t.Fatalf("holder write failed: %v", err)
	}
	// The permit is free again: a plain write must go through.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error { return nil }); err != nil {
		t.Fatalf("write after permit release: %v", err)
	}
}

// TestWriteTxPermitSerializesConcurrentWriters keeps the mutual exclusion
// policy: callbacks on the single write connection must never overlap.
func TestWriteTxPermitSerializesConcurrentWriters(t *testing.T) {
	t.Parallel()
	d, _ := openPermitTestDB(t, 64)
	ctx := context.Background()

	var inside, maxInside atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := d.WriteTx(ctx, func(conn *sql.Conn) error {
				cur := inside.Add(1)
				for {
					m := maxInside.Load()
					if cur <= m || maxInside.CompareAndSwap(m, cur) {
						break
					}
				}
				time.Sleep(2 * time.Millisecond)
				inside.Add(-1)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := maxInside.Load(); got != 1 {
		t.Fatalf("write callbacks overlapped: max concurrent = %d", got)
	}
}

// TestBestEffortWriteTxSkipsWhilePermitHeld keeps the non-blocking policy and
// counts the fallback.
func TestBestEffortWriteTxSkipsWhilePermitHeld(t *testing.T) {
	t.Parallel()
	d, metrics := openPermitTestDB(t, 64)
	ctx := context.Background()

	release := make(chan struct{})
	holderEntered := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- d.WriteTx(ctx, func(conn *sql.Conn) error {
			close(holderEntered)
			<-release
			return nil
		})
	}()
	<-holderEntered
	var releaseOnce sync.Once
	releaseHolder := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseHolder()

	fnCalled := atomic.Bool{}
	start := time.Now()
	err := d.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
		fnCalled.Store(true)
		return nil
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("BestEffortWriteTx while busy must stay silent, got %v", err)
	}
	if fnCalled.Load() {
		t.Fatal("best-effort write must skip while the permit is held")
	}
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("best-effort write blocked %v behind the permit, want skip", elapsed)
	}
	if got := metrics.Snapshot().Counters["sqlite.write_best_effort_fallbacks"]; got != 1 {
		t.Fatalf("expected 1 best-effort fallback, got %d", got)
	}

	releaseHolder()
	if err := <-holderDone; err != nil {
		t.Fatalf("holder write failed: %v", err)
	}
	// With the permit free, the best-effort write runs normally.
	if err := d.BestEffortWriteTx(ctx, func(conn *sql.Conn) error { return nil }); err != nil {
		t.Fatalf("best-effort write after release: %v", err)
	}
	if got := metrics.Snapshot().Counters["sqlite.write_best_effort_fallbacks"]; got != 1 {
		t.Fatalf("expected no extra fallback after the permit was free, got %d", got)
	}
}

// TestWriteTxRecordsStageMetrics checks the split write-latency stages and the
// legacy metric names.
func TestWriteTxRecordsStageMetrics(t *testing.T) {
	t.Parallel()
	d, metrics := openPermitTestDB(t, 64)
	ctx := context.Background()

	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS metric_probe (x INTEGER)`)
		return err
	})
	if err != nil {
		t.Fatalf("WriteTx: %v", err)
	}

	snap := metrics.Snapshot()
	for _, name := range []string{
		"sqlite.write_request_wait_ms",
		"sqlite.write_permit_wait_ms",
		"sqlite.write_conn_wait_ms",
		"sqlite.write_begin_lock_wait_ms",
		"sqlite.write_lock_wait_ms", // legacy name maps to the BEGIN stage
		"sqlite.write_txn_body_ms",
		"sqlite.write_commit_ms",
		"sqlite.write_txn_hold_ms", // legacy name maps to the lock hold
	} {
		if _, ok := snap.TimingsMs[name]; !ok {
			t.Fatalf("missing write stage metric %s in snapshot %+v", name, snap.TimingsMs)
		}
	}
	if got := snap.Counters["sqlite.write_txn"]; got != 1 {
		t.Fatalf("expected 1 committed write txn, got %d", got)
	}
}

// TestRetryBudgetLeft covers the pre-retry deadline validation.
func TestRetryBudgetLeft(t *testing.T) {
	t.Parallel()
	// No deadline: always allowed.
	if !retryBudgetLeft(context.Background(), 250, time.Second) {
		t.Fatal("context without deadline must allow retries")
	}
	// Plenty of budget.
	ctxOk, cancelOk := context.WithDeadline(context.Background(), time.Now().Add(5*time.Second))
	defer cancelOk()
	if !retryBudgetLeft(ctxOk, 250, 100*time.Millisecond) {
		t.Fatal("retry with ample budget must be allowed")
	}
	// Budget below one busy window plus the backoff: stop retrying.
	ctxTight, cancelTight := context.WithDeadline(context.Background(), time.Now().Add(50*time.Millisecond))
	defer cancelTight()
	if retryBudgetLeft(ctxTight, 250, 100*time.Millisecond) {
		t.Fatal("retry without remaining budget must be rejected")
	}
}
