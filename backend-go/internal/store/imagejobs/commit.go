package imagejobs

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagecost"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// UnitTerminal carries the settled terminal payload persisted with a
// successful unit result commit (P1-1).
type UnitTerminal struct {
	Result       map[string]any
	StageTimings map[string]float64
	Duration     string
	CompletedAt  string
	Usage        *imagecost.NormalizedUsage
	Cost         *imagecost.CostEstimate
	Diagnostics  map[string]any
}

// ErrUnitClaimLost reports that a fenced unit write was rejected: the claim
// token no longer owns the unit, its lease expired, or the parent job was
// cancelled. Callers must abandon without a terminal write so recovery or the
// next owner can retry.
var ErrUnitClaimLost = errors.New("image unit claim lost")

// UnitCommitFence re-checks claim ownership, lease validity, and the parent
// job's status on the caller's write transaction connection (P1-1): the final
// image reference commit must land in the same transaction that verifies the
// worker still owns the unit. A rejected fence returns ErrUnitClaimLost.
func (s *Store) UnitCommitFence(unitID, claimToken string) func(ctx context.Context, conn *sql.Conn) error {
	return func(ctx context.Context, conn *sql.Conn) error {
		var (
			parentJobID string
			parentStat  sql.NullString
		)
		if err := conn.QueryRowContext(
			ctx,
			`SELECT parent_job_id, (SELECT status FROM generate_jobs WHERE job_id = image_job_units.parent_job_id)
			 FROM image_job_units
			 WHERE unit_id = ? AND status = 'running' AND claim_token = ?
			   AND (claim_expires_at IS NULL OR claim_expires_at > ?)`,
			unitID, claimToken, utils.UTCNow(time.Now().UTC()),
		).Scan(&parentJobID, &parentStat); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUnitClaimLost
			}
			return err
		}
		if parentStat.Valid && parentStat.String == "cancelled" {
			return ErrUnitClaimLost
		}
		return nil
	}
}

// CommitUnitResultFenced marks one unit successful inside a single write
// transaction that also re-checks the claim fence and the parent job's
// cancellation state (P1-1): the unit result and its image references commit
// atomically, and only while this worker still owns the claim with lease time
// left. publish runs on the transaction connection before the terminal write;
// terminal carries the settled payload persisted on the unit. The fenced
// commit returns (nil, false, nil) when the fence rejected it — callers must
// abandon without a terminal write so recovery or the next owner proceeds.
func (s *Store) CommitUnitResultFenced(
	ctx context.Context,
	unitID, claimToken string,
	publish func(ctx context.Context, conn *sql.Conn) (map[string]any, error),
	terminal UnitTerminal,
) (*UnitRecord, bool, error) {
	now := utils.UTCNow(time.Now().UTC())
	if terminal.CompletedAt == "" {
		terminal.CompletedAt = now
	}
	// Terminal-state flush: commit the queued progress writes now instead of
	// letting the terminal write queue behind a coalesce window. Best-effort,
	// so a failed drain never blocks completion; a progress update that still
	// lands later is fenced out by the status/claim_token filter anyway.
	if s.batcher != nil {
		_ = s.batcher.FlushPending(ctx)
	}
	var out *UnitRecord
	var committed bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		// Claim fence: the unit must still be running under our token with
		// lease time left, and its parent job must not be cancelled. A
		// rejection ends the transaction with nothing published; the caller
		// sees committed=false and abandons.
		if ferr := s.UnitCommitFence(unitID, claimToken)(ctx, conn); ferr != nil {
			if errors.Is(ferr, ErrUnitClaimLost) {
				return nil
			}
			return ferr
		}
		// Publish runs before the terminal write; when it returns a result
		// payload it wins over the pre-set terminal result so the unit
		// persists exactly the entries committed in this transaction.
		if publish != nil {
			published, perr := publish(ctx, conn)
			if perr != nil {
				return perr
			}
			if published != nil {
				terminal.Result = published
			}
		}
		// Terminal write in the same transaction: status = 'success' with the
		// result payload, claim released. The status/claim_token filter keeps
		// a reclaimed owner from overwriting the new owner's state.
		row := conn.QueryRowContext(ctx, `
			UPDATE image_job_units
			SET status = 'success', stage = 'completed', message = 'Image unit completed',
				result_json = ?, stage_timings_json = ?, usage_json = ?, cost_json = ?,
				duration = ?, completed_at = ?, updated_at = ?,
				claimed_by = NULL, claim_token = NULL, claim_expires_at = NULL
			WHERE unit_id = ? AND status = 'running' AND claim_token = ?
			RETURNING `+imageJobUnitColumnsSQL,
			marshalOptionalJSON(terminal.Result), marshalOptionalJSON(terminal.StageTimings),
			marshalOptionalJSON(terminal.Usage), marshalOptionalJSON(terminal.Cost),
			terminal.Duration, terminal.CompletedAt, now, unitID, claimToken,
		)
		rec, scanErr := scanUnitRecord(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil
		}
		if scanErr != nil {
			return scanErr
		}
		out = rec
		committed = true
		return nil
	}, db.WithCritical(), db.WithMetricName("commit_unit_result_fenced"))
	if err != nil {
		return nil, false, err
	}
	return out, committed, nil
}
