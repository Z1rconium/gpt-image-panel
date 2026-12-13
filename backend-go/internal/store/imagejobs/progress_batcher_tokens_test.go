package imagejobs

import (
	"context"
	"database/sql"
	"runtime"
	"testing"
	"time"
)

// TestProgressBatcherFencesSameUnitAcrossClaimTokens reproduces the P0-3
// finding: two leases of the same unit arriving in one batch window must each
// get their own fenced result instead of sharing the last writer's outcome.
func TestProgressBatcherFencesSameUnitAcrossClaimTokens(t *testing.T) {
	t.Parallel()
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()

	unitIDs, tokens := setupRunningUnits(t, store, 1)
	unitID, current := unitIDs[0], tokens[0]

	b := NewProgressBatcher(store, 150*time.Millisecond, 32)
	type result struct {
		stale bool
		rec   *UnitLeaseState
		err   error
	}
	results := make(chan result, 2)
	submit := func(useStale bool) {
		token := current
		if useStale {
			token = "previous-owner-token"
		}
		rec, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitID, ClaimToken: token, Stage: "probe", Message: "probe"})
		results <- result{stale: useStale, rec: rec, err: err}
	}

	go submit(true)
	// Queue the second caller only after the first is pending so both land in
	// one flush window in a fixed order.
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		n := len(b.pending)
		b.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first submission missing")
		}
		runtime.Gosched()
	}
	go submit(false)

	seen := map[bool]*UnitLeaseState{}
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		seen[r.stale] = r.rec
	}
	if seen[true] != nil {
		t.Fatalf("stale token must not be accepted, got %+v", seen[true])
	}
	if seen[false] == nil || seen[false].Stage == nil || *seen[false].Stage != "probe" {
		t.Fatalf("current owner must keep its own result, got %+v", seen[false])
	}
}

// TestProgressBatcherMergesSameTokenUpdates keeps the coalescing behaviour for
// one claim token: both waiters receive the latest write and a pending lease
// extension survives an extension-free update in the same window.
func TestProgressBatcherMergesSameTokenUpdates(t *testing.T) {
	t.Parallel()
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()

	unitIDs, tokens := setupRunningUnits(t, store, 1)
	unitID, token := unitIDs[0], tokens[0]

	b := NewProgressBatcher(store, 150*time.Millisecond, 32)
	type result struct {
		rec *UnitLeaseState
		err error
	}
	results := make(chan result, 2)
	submit := func(message string, expiresAt *string) {
		rec, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitID, ClaimToken: token, Stage: "generating", Message: message, ClaimExpiresAt: expiresAt})
		results <- result{rec: rec, err: err}
	}

	extended := "2099-01-01T01:00:00Z"
	go submit("first", &extended)
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		n := len(b.pending)
		b.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first submission missing")
		}
		runtime.Gosched()
	}
	go submit("second", nil)

	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.rec == nil {
			t.Fatalf("same-token update rejected: %+v", r)
		}
	}

	var stage, expiresAt sql.NullString
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT stage, claim_expires_at FROM image_job_units WHERE unit_id = ?`, unitID).Scan(&stage, &expiresAt)
	}); err != nil {
		t.Fatal(err)
	}
	if !stage.Valid || stage.String != "generating" {
		t.Fatalf("unexpected stage in DB: %v", stage)
	}
	if !expiresAt.Valid || expiresAt.String != extended {
		t.Fatalf("expected merged update to keep the later claim expiry %s, got %v", extended, expiresAt)
	}
}
