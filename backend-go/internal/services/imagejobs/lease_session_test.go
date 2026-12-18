package imagejobs

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

// TestSessionLifecycleRenewalCoversWholeUnit (P1-1): lease renewal started for
// the whole unit lifecycle keeps extending the claim while a sub-operation runs
// far beyond the original lease window, and losing the claim (another owner's
// steal) cancels the lifecycle context promptly instead of letting the stale
// worker finish its writes.
func TestSessionLifecycleRenewalCoversWholeUnit(t *testing.T) {
	svc, database, _, _ := newTestImageJobsService(t, nil)
	enqueueGenerationJob(t, svc, "j-renew", 1, "")

	// Shorten the lease before claiming so the renewal cadence follows it.
	cfg := svc.cfgStore.Load()
	cfg.ImageJobUnitLeaseSeconds = 1
	cfg.ImageJobUnitLeaseRenewSeconds = 0.1
	svc.cfgStore.Swap(cfg)

	claimed, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-a", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || claimed == nil {
		t.Fatalf("claim: unit=%+v err=%v", claimed, err)
	}
	session := NewImageUnitSession(svc, claimed.UnitID, claimed.ParentJobID, "generation", *claimed.ClaimToken, "worker-a")

	lifeCtx := session.StartLeaseMaintenance(context.Background())
	defer session.StopLeaseMaintenance()

	// Run a sub-operation far beyond the 1s lease and verify the renewal
	// keeps pushing the stored claim expiry forward: the claim would have
	// expired without lifecycle-wide renewal.
	deadline := time.Now().Add(3 * time.Second)
	var firstSeen, lastSeen string
	for time.Now().Before(deadline) {
		select {
		case <-lifeCtx.Done():
			t.Fatalf("lifecycle context cancelled while the lease was still renewable: %v", lifeCtx.Err())
		case <-time.After(150 * time.Millisecond):
		}
		var stored sql.NullString
		if err := database.Read(context.Background(), func(conn *sql.Conn) error {
			return conn.QueryRowContext(context.Background(),
				`SELECT claim_expires_at FROM image_job_units WHERE unit_id = ?`, claimed.UnitID).Scan(&stored)
		}); err != nil {
			t.Fatalf("read claim expiry: %v", err)
		}
		if !stored.Valid {
			t.Fatal("claim expiry cleared while the worker still holds the lease")
		}
		if expTime, err := time.Parse(time.RFC3339Nano, stored.String); err == nil {
			if !expTime.After(time.Now()) {
				t.Fatalf("claim expired at %s while the worker was still running: renewal stopped", stored.String)
			}
		}
		// The expiry must never move backward. Consecutive polls may read the
		// SAME value when the renewal goroutine is descheduled under load
		// (race detector / busy CI runner) and no renewal lands inside one
		// 150ms poll window, so equality is tolerated per-poll; the strict
		// advance is asserted once across the whole window below.
		if lastSeen != "" && stored.String < lastSeen {
			t.Fatalf("claim expiry moved backward: %s -> %s", lastSeen, stored.String)
		}
		if firstSeen == "" {
			firstSeen = stored.String
		}
		lastSeen = stored.String
	}
	if lastSeen == "" {
		t.Fatal("claim expiry never observed")
	}
	// Across a 3s window with a 1s lease and a ~100ms renewal cadence the
	// expiry must have advanced; a renewal that never extends the claim is a
	// real bug and must still fail here.
	if lastSeen <= firstSeen {
		t.Fatalf("claim expiry never advanced across the window: %s -> %s (renewal not extending the claim)", firstSeen, lastSeen)
	}
}

// TestSessionLifecycleCancellationOnClaimLoss (P1-1): once another owner holds
// the claim, the lifecycle context is cancelled promptly and the session flips
// to lease-lost.
func TestSessionLifecycleCancellationOnClaimLoss(t *testing.T) {
	svc, database, _, _ := newTestImageJobsService(t, nil)
	enqueueGenerationJob(t, svc, "j-lose", 1, "")

	claimed, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-a", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || claimed == nil {
		t.Fatalf("claim: unit=%+v err=%v", claimed, err)
	}
	session := NewImageUnitSession(svc, claimed.UnitID, claimed.ParentJobID, "generation", *claimed.ClaimToken, "worker-a")

	// Slow the renewal cadence so the stolen claim is detected by renewal
	// instead of racing a concurrent renewal write.
	cfg := svc.cfgStore.Load()
	cfg.ImageJobUnitLeaseSeconds = 1
	cfg.ImageJobUnitLeaseRenewSeconds = 0.1
	svc.cfgStore.Swap(cfg)

	lifeCtx := session.StartLeaseMaintenance(context.Background())
	defer session.StopLeaseMaintenance()

	// Another instance claims the unit (its lease is expired first so the
	// claim SQL can pick it up).
	err = database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(),
			`UPDATE image_job_units SET claim_expires_at = '2000-01-01T00:00:00Z' WHERE unit_id = ?`, claimed.UnitID)
		return err
	})
	if err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	stolen, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-b", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || stolen == nil {
		t.Fatalf("steal claim: unit=%+v err=%v", stolen, err)
	}

	deadline := time.After(5 * time.Second)
	for session.Deadline().IsZero() || !session.IsLeaseLost() {
		select {
		case <-deadline:
			t.Fatal("lease loss never detected after the claim was stolen")
		case <-time.After(20 * time.Millisecond):
		}
	}
	select {
	case <-lifeCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("lifecycle context not cancelled after lease loss")
	}
}

// TestCommitUnitResultFencedSingleOwner proves at most one effective result per
// logical image: a stale owner's fenced commit is rejected, the current
// owner's commit publishes the gallery reference and terminal state once, and
// a repeat commit is fenced out by the released claim.
func TestCommitUnitResultFencedSingleOwner(t *testing.T) {
	svc, database, _, _ := newTestImageJobsService(t, nil)
	enqueueGenerationJob(t, svc, "j-commit", 1, "")

	claimed, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-a", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || claimed == nil {
		t.Fatalf("claim: unit=%+v err=%v", claimed, err)
	}

	// Expire the first claim so the reclaim SQL can pick the unit up, then
	// reclaim it as another owner; the stale token's commit must lose.
	err = svc.db.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, werr := conn.ExecContext(context.Background(),
			`UPDATE image_job_units SET claim_expires_at = '2000-01-01T00:00:00Z' WHERE unit_id = ?`, claimed.UnitID)
		return werr
	})
	if err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	reclaimed, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-b", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || reclaimed == nil {
		t.Fatalf("reclaim: unit=%+v err=%v", reclaimed, err)
	}
	if reclaimed.UnitID != claimed.UnitID || *reclaimed.ClaimToken == *claimed.ClaimToken {
		t.Fatalf("expected the same unit reclaimed with a new token, got %+v -> %+v", claimed, reclaimed)
	}

	publish := func(ctx context.Context, conn *sql.Conn) (map[string]any, error) {
		return map[string]any{"images": []any{map[string]any{"image_id": "img-1"}}}, nil
	}

	// Stale owner: fence rejects with committed=false and no error.
	if _, committed, err := svc.store.CommitUnitResultFenced(context.Background(), claimed.UnitID, *claimed.ClaimToken, publish, ijstore.UnitTerminal{
		Result:       map[string]any{"images": []any{}},
		StageTimings: map[string]float64{},
		Duration:     "1.00s",
	}); err != nil || committed {
		t.Fatalf("stale commit must be fenced out, got committed=%v err=%v", committed, err)
	}
	var rows int
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM image_job_units WHERE status = 'success'`).Scan(&rows)
	}); err != nil {
		t.Fatalf("count success units: %v", err)
	}
	if rows != 0 {
		t.Fatalf("stale owner committed %d success units", rows)
	}

	// Current owner: the fenced commit lands once.
	row, committed, err := svc.store.CommitUnitResultFenced(context.Background(), reclaimed.UnitID, *reclaimed.ClaimToken, publish, ijstore.UnitTerminal{
		StageTimings: map[string]float64{},
		Duration:     "1.00s",
	})
	if err != nil || !committed || row == nil {
		t.Fatalf("owner commit: committed=%v row=%+v err=%v", committed, row, err)
	}
	if row.Result == nil || len(row.Result["images"].([]any)) != 1 {
		t.Fatalf("result payload not persisted: %+v", row.Result)
	}

	// A repeat commit with the same token is fenced out (claim released).
	if _, committed, err := svc.store.CommitUnitResultFenced(context.Background(), reclaimed.UnitID, *reclaimed.ClaimToken, publish, ijstore.UnitTerminal{Duration: "1.00s"}); err != nil || committed {
		t.Fatalf("repeat commit must be fenced out, got committed=%v err=%v", committed, err)
	}
}

// TestUnitCommitFenceRejectsCancelledParent: a commit whose parent job was
// cancelled must be rejected in the same transaction.
func TestUnitCommitFenceRejectsCancelledParent(t *testing.T) {
	svc, _, _, _ := newTestImageJobsService(t, nil)
	enqueueGenerationJob(t, svc, "j-cancel", 1, "")

	claimed, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-a", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || claimed == nil {
		t.Fatalf("claim: unit=%+v err=%v", claimed, err)
	}
	if _, _, _, err := svc.store.CancelGenerateJobWithCountsTx(context.Background(), "j-cancel", "user cancelled"); err != nil {
		t.Fatalf("cancel parent: %v", err)
	}

	var fenceErr error
	err = svc.db.WriteTx(context.Background(), func(conn *sql.Conn) error {
		fenceErr = svc.store.UnitCommitFence(claimed.UnitID, *claimed.ClaimToken)(context.Background(), conn)
		return nil
	})
	if err != nil {
		t.Fatalf("fence tx: %v", err)
	}
	if !errors.Is(fenceErr, ijstore.ErrUnitClaimLost) {
		t.Fatalf("cancelled parent must reject the commit, got %v", fenceErr)
	}
}

// TestUnitCommitFenceRejectsExpiredLease: a commit whose lease already expired
// must be rejected even when the claim token still matches (P1-1 lease
// validity).
func TestUnitCommitFenceRejectsExpiredLease(t *testing.T) {
	svc, database, _, _ := newTestImageJobsService(t, nil)
	enqueueGenerationJob(t, svc, "j-expired", 1, "")

	claimed, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-a", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || claimed == nil {
		t.Fatalf("claim: unit=%+v err=%v", claimed, err)
	}
	err = database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(),
			`UPDATE image_job_units SET claim_expires_at = '2000-01-01T00:00:00Z' WHERE unit_id = ?`, claimed.UnitID)
		return err
	})
	if err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	var fenceErr error
	err = svc.db.WriteTx(context.Background(), func(conn *sql.Conn) error {
		fenceErr = svc.store.UnitCommitFence(claimed.UnitID, *claimed.ClaimToken)(context.Background(), conn)
		return nil
	})
	if err != nil {
		t.Fatalf("fence tx: %v", err)
	}
	if !errors.Is(fenceErr, ijstore.ErrUnitClaimLost) {
		t.Fatalf("expired lease must reject the commit, got %v", fenceErr)
	}
}

// TestUnitCommitFenceConcurrentClaims: two instances attempting to claim and
// commit the same unit concurrently produce exactly one effective result.
func TestUnitCommitFenceConcurrentClaims(t *testing.T) {
	svc, database, _, _ := newTestImageJobsService(t, nil)
	enqueueGenerationJob(t, svc, "j-race", 1, "")

	claimed, err := svc.store.ClaimNextImageJobUnit(context.Background(), "worker-a", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || claimed == nil {
		t.Fatalf("claim: unit=%+v err=%v", claimed, err)
	}

	var wg sync.WaitGroup
	var successes atomic.Int32
	tokens := []string{*claimed.ClaimToken, newClaimTokenHex(), newClaimTokenHex()}
	for i, token := range tokens {
		wg.Add(1)
		go func(idx int, token string) {
			defer wg.Done()
			_, committed, err := svc.store.CommitUnitResultFenced(context.Background(), claimed.UnitID, token, func(ctx context.Context, conn *sql.Conn) (map[string]any, error) {
				return map[string]any{"images": []any{map[string]any{"worker": idx}}}, nil
			}, ijstore.UnitTerminal{Duration: "1.00s"})
			if err == nil && committed {
				successes.Add(1)
			}
		}(i, token)
	}
	wg.Wait()

	if successes.Load() != 1 {
		t.Fatalf("%d commits landed for one logical image, want exactly 1", successes.Load())
	}
	var rows int
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM image_job_units WHERE status = 'success'`).Scan(&rows)
	}); err != nil {
		t.Fatalf("count success units: %v", err)
	}
	if rows != 1 {
		t.Fatalf("%d success units, want exactly 1", rows)
	}
}
