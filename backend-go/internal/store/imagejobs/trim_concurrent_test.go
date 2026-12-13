package imagejobs

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
)

// TestTrimGenerateJobsConcurrentCompletionsKeepsActiveAndCap reproduces the
// P1-8 trim race: completions flip jobs terminal while settlement-time trims
// run concurrently. Every trim must recompute the excess INSIDE its write
// transaction, never delete an active (queued/running) task's rows, and
// converge to exactly the cap instead of cutting below it with a stale delta.
func TestTrimGenerateJobsConcurrentCompletionsKeepsActiveAndCap(t *testing.T) {
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()

	const (
		activeCount = 3
		totalJobs   = 24
		keepCap     = 5
	)

	jobIDs := make([]string, 0, totalJobs)
	for i := 0; i < totalJobs; i++ {
		id := fmt.Sprintf("job-%02d", i)
		parent := &JobRecord{JobID: id, Status: "queued"}
		if _, _, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": id}, 1, "p1", "Default", "/v1/images/generations", nil, 0, 0, 100, 800); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
		jobIDs = append(jobIDs, id)
	}
	active := jobIDs[:activeCount]
	// Mark the protected jobs as actively running; the settlement trim must
	// never select queued/running rows.
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE generate_jobs SET status = 'running' WHERE job_id IN (?, ?, ?)`, active[0], active[1], active[2])
		return err
	}); err != nil {
		t.Fatalf("mark running: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, totalJobs)
	start := make(chan struct{})
	for _, id := range jobIDs[activeCount:] {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			<-start
			// Completion, like services/imagejobs.SettleTerminal: a guarded
			// status flip followed by the settlement-time trim.
			if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, `UPDATE generate_jobs SET status = 'success' WHERE job_id = ? AND status = 'queued'`, id)
				return err
			}); err != nil {
				errs <- err
				return
			}
			if err := store.TrimGenerateJobs(ctx, keepCap); err != nil {
				errs <- err
			}
		}(id)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Active tasks must never be touched.
	for _, id := range active {
		var status string
		if err := database.Read(ctx, func(conn *sql.Conn) error {
			return conn.QueryRowContext(ctx, `SELECT status FROM generate_jobs WHERE job_id = ?`, id).Scan(&status)
		}); err != nil {
			t.Fatalf("active job %s missing: %v", id, err)
		}
		if status != "running" {
			t.Fatalf("active job %s must stay running, got %q", id, status)
		}
	}

	// The table converges to exactly the cap: active jobs plus the newest
	// terminal ones. A stale-delta trim would cut below it.
	var jobs, units int
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM generate_jobs`).Scan(&jobs); err != nil {
			return err
		}
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM image_job_units`).Scan(&units)
	}); err != nil {
		t.Fatalf("count: %v", err)
	}
	if jobs != keepCap {
		t.Fatalf("expected %d jobs after concurrent trims, got %d", keepCap, jobs)
	}
	if units != keepCap {
		t.Fatalf("expected units of trimmed jobs to cascade to %d, got %d", keepCap, units)
	}
}

// TestTrimGenerateJobsMergesRecentIdleTrim checks the cheap merge of repeated
// settlement invocations: within the merge window a call whose count read
// shows the table at or under the cap skips the write transaction entirely,
// while a call that sees an excess over the cap still trims it.
func TestTrimGenerateJobsMergesRecentIdleTrim(t *testing.T) {
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()

	jobIDs := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("job-%02d", i)
		parent := &JobRecord{JobID: id, Status: "queued"}
		if _, _, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": id}, 1, "p1", "Default", "/v1/images/generations", nil, 0, 0, 100, 800); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
		jobIDs = append(jobIDs, id)
	}

	// First trim: nothing over the cap, no write txn yet.
	if got := metricsWriteTxnDelta(t, store, func() {
		if err := store.TrimGenerateJobs(ctx, 4); err != nil {
			t.Fatalf("first trim: %v", err)
		}
	}); got != 0 {
		t.Fatalf("expected the at-cap trim to skip the write txn, got %d", got)
	}

	// A second call inside the merge window at the cap still skips.
	if got := metricsWriteTxnDelta(t, store, func() {
		if err := store.TrimGenerateJobs(ctx, 4); err != nil {
			t.Fatalf("merged trim: %v", err)
		}
	}); got != 0 {
		t.Fatalf("expected the within-window trim at the cap to skip the write txn, got %d", got)
	}

	// A terminal completion plus a new enqueue push the table over the cap:
	// the next trim must run the write transaction again and remove exactly
	// the excess.
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE generate_jobs SET status = 'success' WHERE job_id = ?`, jobIDs[0])
		return err
	}); err != nil {
		t.Fatalf("complete job: %v", err)
	}
	fifth := &JobRecord{JobID: "job-04", Status: "queued"}
	if _, _, err := store.EnqueueImageJob(ctx, fifth, "generation", map[string]any{"prompt": "job-04"}, 1, "p1", "Default", "/v1/images/generations", nil, 0, 0, 100, 800); err != nil {
		t.Fatalf("enqueue fifth: %v", err)
	}
	if got := metricsWriteTxnDelta(t, store, func() {
		if err := store.TrimGenerateJobs(ctx, 4); err != nil {
			t.Fatalf("trim over cap: %v", err)
		}
	}); got != 1 {
		t.Fatalf("expected exactly 1 write txn for the over-cap trim, got %d", got)
	}
	var jobs int
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM generate_jobs`).Scan(&jobs)
	}); err != nil {
		t.Fatalf("count: %v", err)
	}
	if jobs != 4 {
		t.Fatalf("expected the completion to be trimmed back to the cap, got %d jobs", jobs)
	}
}

// metricsWriteTxnDelta counts sqlite.write_txn increments emitted by fn.
func metricsWriteTxnDelta(t *testing.T, store *Store, fn func()) int64 {
	t.Helper()
	before := store.metrics.Snapshot().Counters["sqlite.write_txn"]
	fn()
	after := store.metrics.Snapshot().Counters["sqlite.write_txn"]
	return after - before
}
