package imagejobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagecost"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// GetImageJobUnit reads one image_job_units row by unitID.
func (s *Store) GetImageJobUnit(ctx context.Context, unitID string) (*UnitRecord, error) {
	var out *UnitRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `SELECT `+imageJobUnitColumnsSQL+` FROM image_job_units WHERE unit_id = ?`, unitID)
		rec, err := scanUnitRecord(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		out = rec
		return err
	}, db.WithMetricName("get_image_job_unit"))
	return out, err
}

// GetUnitsForParent reads all units belonging to parentJobID ordered by unit_index ASC.
func (s *Store) GetUnitsForParent(ctx context.Context, parentJobID string) ([]*UnitRecord, error) {
	var out []*UnitRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var err error
		out, err = getUnitsForParentOnConn(ctx, conn, parentJobID)
		return err
	}, db.WithMetricName("get_image_job_units"))
	return out, err
}

func getUnitsForParentOnConn(ctx context.Context, conn *sql.Conn, parentJobID string) ([]*UnitRecord, error) {
	rows, err := conn.QueryContext(ctx, `SELECT `+imageJobUnitColumnsSQL+` FROM image_job_units WHERE parent_job_id = ? ORDER BY unit_index ASC`, parentJobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var units []*UnitRecord
	for rows.Next() {
		u, serr := scanUnitRecord(rows)
		if serr != nil {
			return nil, serr
		}
		units = append(units, u)
	}
	return units, rows.Err()
}

// HasClaimableImageJobUnit performs a read-only precheck before entering a claim write transaction.
func (s *Store) HasClaimableImageJobUnit(ctx context.Context, now string, maxAttempts int, runningLimit *int, maxRecoveries int) (bool, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxRecoveries < 1 {
		maxRecoveries = ImageJobUnitMaxRecoveries
	}
	var found bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var dummy int
		var query string
		var args []any
		const candidatesCTE = `
			expired_candidate(unit_id) AS (
				SELECT unit_id FROM image_job_units
				WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at <= ?
				  AND (attempts < ? OR (checkpointed = 1 AND recovery_count < ?))
				LIMIT 1
			),
			queued_candidate(unit_id) AS (
				SELECT unit_id FROM image_job_units WHERE status = 'queued' LIMIT 1
			)`
		if runningLimit == nil {
			query = `WITH` + candidatesCTE + `
				SELECT 1 FROM (SELECT unit_id FROM expired_candidate UNION ALL SELECT unit_id FROM queued_candidate) LIMIT 1`
			args = []any{now, maxAttempts, maxRecoveries}
		} else {
			lim := max(1, *runningLimit)
			query = `WITH running_count(value) AS (
					SELECT COUNT(*) FROM image_job_units WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at > ?
				),` + candidatesCTE + `
				SELECT 1 FROM (SELECT unit_id FROM expired_candidate UNION ALL SELECT unit_id FROM queued_candidate)
				WHERE (SELECT value FROM running_count) < ? LIMIT 1`
			args = []any{now, now, maxAttempts, maxRecoveries, lim}
		}
		err := conn.QueryRowContext(ctx, query, args...).Scan(&dummy)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	}, db.WithMetricName("has_claimable_image_unit"))
	return found, err
}

// ClaimNextImageJobUnit atomically claims the highest-priority expired or queued unit under runningLimit.
func (s *Store) ClaimNextImageJobUnit(
	ctx context.Context,
	workerID, claimToken, leaseExpiresAt, now string,
	runningLimit, maxAttempts, maxRecoveries int,
) (*UnitRecord, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxRecoveries < 1 {
		maxRecoveries = ImageJobUnitMaxRecoveries
	}
	if runningLimit < 1 {
		runningLimit = 1
	}
	var claimed *UnitRecord
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `
			WITH
				running_count(value) AS (
					SELECT COUNT(*) FROM image_job_units
					WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at > ?
				),
				expired_candidate(unit_id, priority) AS (
					SELECT unit_id, 0 FROM image_job_units
					WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at <= ?
					  AND (attempts < ? OR (checkpointed = 1 AND recovery_count < ?))
					ORDER BY claim_expires_at ASC, created_at ASC, unit_index ASC
					LIMIT 1
				),
				queued_candidate(unit_id, priority) AS (
					SELECT unit_id, 1 FROM image_job_units
					WHERE status = 'queued'
					ORDER BY created_at ASC, unit_index ASC
					LIMIT 1
				),
				candidate(unit_id, priority) AS (
					SELECT unit_id, priority FROM expired_candidate
					UNION ALL
					SELECT unit_id, priority FROM queued_candidate
					ORDER BY priority ASC
					LIMIT 1
				)
			UPDATE image_job_units
			SET status = 'running',
				claimed_by = ?,
				claim_token = ?,
				attempts = attempts + 1,
				recovery_count = recovery_count + CASE WHEN status = 'running' THEN 1 ELSE 0 END,
				claim_expires_at = ?,
				stage = COALESCE(NULLIF(stage, 'queued'), stage),
				message = COALESCE(message, 'Running image unit'),
				started_at = COALESCE(started_at, ?),
				updated_at = ?
			WHERE unit_id = (SELECT unit_id FROM candidate)
			  AND (SELECT value FROM running_count) < ?
			RETURNING `+imageJobUnitColumnsSQL,
			now, now, maxAttempts, maxRecoveries,
			workerID, claimToken, leaseExpiresAt, now, now, runningLimit,
		)
		rec, err := scanUnitRecord(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		claimed = rec
		return err
	}, db.WithMetricName("claim_image_job_unit"))
	if claimed != nil {
		if claimed.Attempts > 1 {
			s.incMetric("image_jobs.unit_reclaimed", 1)
		}
		if claimed.RecoveryCount > 1 {
			s.incMetric("image_jobs.unit_recovered", 1)
		}
	}
	return claimed, err
}

// ClaimImageJobUnits claims up to limit expired-or-queued units in one write
// transaction, selecting candidates in priority order (reclaimed expired units
// before queued units, oldest first). The single-unit claim path costs one
// write transaction per unit, which is what a dispatch burst amplifies.
func (s *Store) ClaimImageJobUnits(
	ctx context.Context,
	workerID, claimToken, leaseExpiresAt, now string,
	limit, runningLimit, maxAttempts, maxRecoveries int,
) ([]*UnitRecord, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxRecoveries < 1 {
		maxRecoveries = ImageJobUnitMaxRecoveries
	}
	if runningLimit < 1 {
		runningLimit = 1
	}
	// Claiming past the running limit is pointless: the UPDATE guard would drop
	// the extra rows anyway.
	limit = min(limit, runningLimit)
	if limit < 1 {
		return nil, nil
	}

	var claimed []*UnitRecord
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		claimed = claimed[:0]
		rows, err := conn.QueryContext(ctx, `
			WITH
				running_count(value) AS (
					SELECT COUNT(*) FROM image_job_units
					WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at > ?
				),
				candidate(unit_id, priority, claim_expires_at, created_at, unit_index) AS (
					SELECT unit_id, 0, claim_expires_at, created_at, unit_index FROM image_job_units
					WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at <= ?
					  AND (attempts < ? OR (checkpointed = 1 AND recovery_count < ?))
					UNION ALL
					SELECT unit_id, 1, claim_expires_at, created_at, unit_index FROM image_job_units
					WHERE status = 'queued'
				),
				selected(unit_id) AS (
					SELECT unit_id FROM candidate
					ORDER BY priority ASC, claim_expires_at ASC, created_at ASC, unit_index ASC
					LIMIT MAX(0, MIN(?, ? - (SELECT value FROM running_count)))
				)
			UPDATE image_job_units
			SET status = 'running',
				claimed_by = ?,
				claim_token = ?,
				attempts = attempts + 1,
				recovery_count = recovery_count + CASE WHEN status = 'running' THEN 1 ELSE 0 END,
				claim_expires_at = ?,
				stage = COALESCE(NULLIF(stage, 'queued'), stage),
				message = COALESCE(message, 'Running image unit'),
				started_at = COALESCE(started_at, ?),
				updated_at = ?
			WHERE unit_id IN (SELECT unit_id FROM selected)
			  AND (SELECT value FROM running_count) < ?
			RETURNING `+imageJobUnitColumnsSQL,
			now, now, maxAttempts, maxRecoveries, limit, runningLimit,
			workerID, claimToken, leaseExpiresAt, now, now, runningLimit,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, serr := scanUnitRecord(rows)
			if serr != nil {
				return serr
			}
			claimed = append(claimed, rec)
		}
		return rows.Err()
	}, db.WithMetricName("claim_image_job_units"))
	if err != nil {
		return nil, err
	}
	for _, rec := range claimed {
		if rec.Attempts > 1 {
			s.incMetric("image_jobs.unit_reclaimed", 1)
		}
		if rec.RecoveryCount > 1 {
			s.incMetric("image_jobs.unit_recovered", 1)
		}
	}
	return claimed, nil
}

// RenewImageJobUnitLease extends claim_expires_at under the claim_token fence WITHOUT touching updated_at.
func (s *Store) RenewImageJobUnitLease(ctx context.Context, unitID, claimToken, claimExpiresAt string) (bool, error) {
	var renewed bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE image_job_units SET claim_expires_at = ? WHERE unit_id = ? AND status = 'running' AND claim_token = ?`,
			claimExpiresAt, unitID, claimToken,
		)
		if err != nil {
			return err
		}
		aff, _ := res.RowsAffected()
		renewed = aff == 1
		return nil
	}, db.WithMetricName("renew_image_job_unit_lease"))
	return renewed, err
}

// WriteImageJobUnitRemote persists async provider checkpoint state under the unit's claim_token fence.
func (s *Store) WriteImageJobUnitRemote(ctx context.Context, unitID, claimToken string, remote map[string]any, checkpointed bool) (bool, error) {
	now := utils.UTCNow(time.Now().UTC())
	cp := 0
	if checkpointed {
		cp = 1
	}
	var wrote bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE image_job_units SET remote_json = ?, checkpointed = ?, updated_at = ?
			 WHERE unit_id = ? AND status = 'running' AND claim_token = ?`,
			marshalOptionalJSON(remote), cp, now, unitID, claimToken,
		)
		if err != nil {
			return err
		}
		aff, _ := res.RowsAffected()
		wrote = aff == 1
		return nil
	}, db.WithCritical(), db.WithMetricName("write_image_job_unit_remote"))
	return wrote, err
}

// ExpireExhaustedImageJobUnits marks expired running units with no recovery path left as interrupted.
func (s *Store) ExpireExhaustedImageJobUnits(ctx context.Context, now string, maxAttempts, maxRecoveries int) ([]*UnitRecord, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxRecoveries < 1 {
		maxRecoveries = ImageJobUnitMaxRecoveries
	}
	var affected []*UnitRecord
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
			SELECT unit_id FROM image_job_units
			WHERE status = 'running' AND claim_expires_at IS NOT NULL AND claim_expires_at <= ?
			  AND attempts >= ? AND (checkpointed = 0 OR recovery_count >= ?)
			ORDER BY claim_expires_at ASC, created_at ASC, unit_index ASC`,
			now, maxAttempts, maxRecoveries,
		)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				_ = rows.Close()
				return serr
			}
			ids = append(ids, id)
		}
		_ = rows.Close()
		if len(ids) == 0 {
			return nil
		}
		ph := strings.Repeat("?,", len(ids)-1) + "?"
		args := make([]any, 0, len(ids)+2)
		args = append(args, now, now)
		for _, id := range ids {
			args = append(args, id)
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE image_job_units
			SET status = 'interrupted',
				stage = 'interrupted',
				message = CASE WHEN checkpointed = 1 THEN 'Unit recovery limit reached' ELSE 'Unit lease expired after repeated attempts' END,
				error = CASE WHEN checkpointed = 1 THEN 'Remote task recovery was interrupted too many times' ELSE 'Unit lease expired after multiple attempts' END,
				claimed_by = NULL, claim_token = NULL, claim_expires_at = NULL,
				completed_at = ?, updated_at = ?
			WHERE unit_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
		idArgs := make([]any, len(ids))
		for i, id := range ids {
			idArgs[i] = id
		}
		uRows, err := conn.QueryContext(ctx, `SELECT `+imageJobUnitColumnsSQL+` FROM image_job_units WHERE unit_id IN (`+ph+`)`, idArgs...)
		if err != nil {
			return err
		}
		defer uRows.Close()
		for uRows.Next() {
			u, serr := scanUnitRecord(uRows)
			if serr != nil {
				return serr
			}
			affected = append(affected, u)
		}
		return uRows.Err()
	}, db.WithMetricName("expire_exhausted_image_units"))
	if len(affected) > 0 {
		s.incMetric("image_jobs.unit_exhausted", int64(len(affected)))
	}
	return affected, err
}

// ProgressBatchItem describes one fenced image unit progress update in a group-commit batch.
type ProgressBatchItem struct {
	UnitID         string
	ClaimToken     string
	Stage          string
	Message        string
	ClaimExpiresAt *string
}

// UpdateImageJobUnitProgress updates stage/message under the claim_token fence.
// It returns only the light lease projection; callers use it to detect claim loss.
func (s *Store) UpdateImageJobUnitProgress(ctx context.Context, unitID, claimToken, stage, message string, claimExpiresAt *string) (*UnitLeaseState, error) {
	now := utils.UTCNow(time.Now().UTC())
	var out *UnitLeaseState
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `
			UPDATE image_job_units
			SET stage = ?, message = ?, claim_expires_at = COALESCE(?, claim_expires_at), updated_at = ?
			WHERE unit_id = ? AND status = 'running' AND claim_token = ?
			RETURNING `+imageJobUnitLeaseColumnsSQL,
			stage, sanitizeStrVal(message), nullStrPtrVal(claimExpiresAt), now, unitID, claimToken,
		)
		rec, err := scanUnitLeaseState(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		out = rec
		return err
	}, db.WithMetricName("update_image_job_unit_progress"))
	return out, err
}

// BatchUpdateImageJobUnitProgress applies multiple fenced progress updates in a single SQLite write transaction.
// Any unit whose claim_token no longer owns the row yields nil in its result slot without aborting siblings.
func (s *Store) BatchUpdateImageJobUnitProgress(ctx context.Context, items []ProgressBatchItem) ([]*UnitLeaseState, error) {
	if len(items) == 0 {
		return nil, nil
	}
	now := utils.UTCNow(time.Now().UTC())
	results := make([]*UnitLeaseState, len(items))
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(ctx, `
			UPDATE image_job_units
			SET stage = ?, message = ?, claim_expires_at = COALESCE(?, claim_expires_at), updated_at = ?
			WHERE unit_id = ? AND status = 'running' AND claim_token = ?
			RETURNING `+imageJobUnitLeaseColumnsSQL)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		for i, item := range items {
			row := stmt.QueryRowContext(
				ctx,
				item.Stage, sanitizeStrVal(item.Message), nullStrPtrVal(item.ClaimExpiresAt), now, item.UnitID, item.ClaimToken,
			)
			rec, rerr := scanUnitLeaseState(row)
			if errors.Is(rerr, sql.ErrNoRows) {
				results[i] = nil
				continue
			}
			if rerr != nil {
				return rerr
			}
			results[i] = rec
		}
		return nil
	}, db.WithMetricName("batch_update_image_job_unit_progress"))
	return results, err
}

// UpdateImageJobUnitProgressBatched coalesces concurrent progress updates into a group-commit transaction
// unless GO_PROGRESS_GROUP_COMMIT is disabled.
func (s *Store) UpdateImageJobUnitProgressBatched(ctx context.Context, unitID, claimToken, stage, message string, claimExpiresAt *string) (*UnitLeaseState, error) {
	if s.db != nil {
		if cfg := s.db.Config(); cfg != nil && !cfg.GoProgressGroupCommit {
			return s.UpdateImageJobUnitProgress(ctx, unitID, claimToken, stage, message, claimExpiresAt)
		}
	}
	if s.batcher == nil {
		return s.UpdateImageJobUnitProgress(ctx, unitID, claimToken, stage, message, claimExpiresAt)
	}
	return s.batcher.Submit(ctx, ProgressBatchItem{
		UnitID:         unitID,
		ClaimToken:     claimToken,
		Stage:          stage,
		Message:        message,
		ClaimExpiresAt: claimExpiresAt,
	})
}

// CompleteImageJobUnit marks one unit as success under its claim_token fence (with critical retry policy).
func (s *Store) CompleteImageJobUnit(
	ctx context.Context,
	unitID, claimToken string,
	result map[string]any,
	stageTimings map[string]float64,
	duration, completedAt string,
	usage *imagecost.NormalizedUsage,
	cost *imagecost.CostEstimate,
) (*UnitRecord, error) {
	now := utils.UTCNow(time.Now().UTC())
	var out *UnitRecord
	// Terminal-state flush: commit the queued progress writes now instead of
	// letting the terminal write queue behind a coalesce window. Best-effort,
	// so a failed drain never blocks completion; a progress update that still
	// lands later is fenced out by the status/claim_token filter anyway.
	if s.batcher != nil {
		_ = s.batcher.FlushPending(ctx)
	}
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `
			UPDATE image_job_units
			SET status = 'success', stage = 'completed', message = 'Image unit completed',
				result_json = ?, stage_timings_json = ?, usage_json = ?, cost_json = ?,
				duration = ?, completed_at = ?, updated_at = ?,
				claimed_by = NULL, claim_token = NULL, claim_expires_at = NULL
			WHERE unit_id = ? AND status = 'running' AND claim_token = ?
			RETURNING `+imageJobUnitColumnsSQL,
			marshalOptionalJSON(result), marshalOptionalJSON(stageTimings),
			marshalOptionalJSON(usage), marshalOptionalJSON(cost),
			duration, completedAt, now, unitID, claimToken,
		)
		rec, err := scanUnitRecord(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		out = rec
		return err
	}, db.WithCritical(), db.WithMetricName("complete_image_job_unit"))
	return out, err
}

// FailImageJobUnit marks one unit terminal error/upstream_error under its claim_token fence (with critical retry policy).
func (s *Store) FailImageJobUnit(
	ctx context.Context,
	unitID, claimToken, status, stage, message, errText string,
	stageTimings map[string]float64,
	duration, completedAt string,
	usage *imagecost.NormalizedUsage,
	cost *imagecost.CostEstimate,
	diagnostics map[string]any,
) (*UnitRecord, error) {
	now := utils.UTCNow(time.Now().UTC())
	if completedAt == "" {
		completedAt = now
	}
	if stageTimings == nil {
		stageTimings = map[string]float64{}
	}
	var out *UnitRecord
	// See CompleteImageJobUnit: drain queued progress before the terminal write.
	if s.batcher != nil {
		_ = s.batcher.FlushPending(ctx)
	}
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `
			UPDATE image_job_units
			SET status = ?, stage = ?, message = ?, error = ?,
				stage_timings_json = ?,
				usage_json = COALESCE(?, usage_json),
				cost_json = COALESCE(?, cost_json),
				diagnostics_json = COALESCE(?, diagnostics_json),
				duration = ?, completed_at = ?, updated_at = ?,
				claimed_by = NULL, claim_token = NULL, claim_expires_at = NULL
			WHERE unit_id = ? AND status = 'running' AND claim_token = ?
			RETURNING `+imageJobUnitColumnsSQL,
			status, stage, sanitizeStrVal(message), sanitizeStrVal(errText),
			marshalOptionalJSON(stageTimings),
			marshalOptionalJSON(usage), marshalOptionalJSON(cost), marshalOptionalJSON(diagnostics),
			strPtrIfNotEmpty(duration), completedAt, now, unitID, claimToken,
		)
		rec, err := scanUnitRecord(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		out = rec
		return err
	}, db.WithCritical(), db.WithMetricName("fail_image_job_unit"))
	return out, err
}

func aggregateUnits(units []*UnitRecord) *UnitAggregate {
	agg := &UnitAggregate{
		Total:        len(units),
		Images:       []generation.GenerateJobImage{},
		StageTimings: map[string]float64{},
		Units:        units,
	}
	var usages []*imagecost.NormalizedUsage
	var costs []*imagecost.CostEstimate

	for _, u := range units {
		usages = append(usages, u.Usage)
		costs = append(costs, u.Cost)
		if TerminalStatuses[u.Status] {
			agg.Completed++
		}
		switch u.Status {
		case "success":
			agg.SuccessCount++
			if rawImgs, ok := u.Result["images"].([]any); ok {
				for idx, raw := range rawImgs {
					if m, ok := raw.(map[string]any); ok {
						img := mapToJobImage(m, u.UnitIndex, idx)
						agg.Images = append(agg.Images, img)
					}
				}
			}
			for k, v := range u.StageTimings {
				agg.StageTimings[k] += v
			}
		case "error", "upstream_error":
			agg.FailureCount++
			agg.Failures = append(agg.Failures, u)
		case "cancelled":
			agg.CancelledCount++
		case "running":
			agg.RunningCount++
		case "queued":
			agg.QueuedCount++
		}
	}
	agg.AllTerminal = agg.Total > 0 && agg.Completed == agg.Total
	agg.AllFailed = agg.Total > 0 && agg.FailureCount == agg.Total
	agg.AllCancelled = agg.Total > 0 && agg.CancelledCount == agg.Total
	agg.Usage = imagecost.SumUsage(usages)
	agg.Cost = imagecost.SumCosts(costs)
	return agg
}

// aggregateUnitsForParentOnConn reads only the columns parent aggregation consumes: the
// per-unit counters, failure detail, timing/usage columns, and result_json for units that
// actually produced images. Claim bookkeeping, request_json, edit_sources_json, remote_json
// and diagnostics_json stay out of every aggregation read.
func aggregateUnitsForParentOnConn(ctx context.Context, conn *sql.Conn, parentJobID string) (*UnitAggregate, error) {
	rows, err := conn.QueryContext(
		ctx,
		`SELECT unit_index, status, error, message, duration, started_at, completed_at,
			CASE WHEN status = 'success' THEN result_json END,
			CASE WHEN status = 'success' THEN stage_timings_json END,
			usage_json, cost_json
		FROM image_job_units WHERE parent_job_id = ? ORDER BY unit_index ASC`,
		parentJobID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	units := make([]*UnitRecord, 0, 8)
	for rows.Next() {
		var (
			u                                    UnitRecord
			errCol, msgCol, duration             sql.NullString
			startedAt, completedAt               sql.NullString
			resJSON, stJSON, usageJSON, costJSON sql.NullString
		)
		if serr := rows.Scan(
			&u.UnitIndex, &u.Status, &errCol, &msgCol, &duration, &startedAt, &completedAt,
			&resJSON, &stJSON, &usageJSON, &costJSON,
		); serr != nil {
			return nil, serr
		}
		u.Error = nullStrPtr(errCol)
		u.Message = nullStrPtr(msgCol)
		u.Duration = nullStrPtr(duration)
		u.StartedAt = nullStrPtr(startedAt)
		u.CompletedAt = nullStrPtr(completedAt)
		if resJSON.Valid && resJSON.String != "" {
			_ = json.Unmarshal([]byte(resJSON.String), &u.Result)
		}
		if u.Result == nil {
			u.Result = map[string]any{}
		}
		if stJSON.Valid && stJSON.String != "" {
			_ = json.Unmarshal([]byte(stJSON.String), &u.StageTimings)
		}
		if u.StageTimings == nil {
			u.StageTimings = map[string]float64{}
		}
		if usageJSON.Valid && usageJSON.String != "" {
			var usg imagecost.NormalizedUsage
			if json.Unmarshal([]byte(usageJSON.String), &usg) == nil {
				u.Usage = &usg
			}
		}
		if costJSON.Valid && costJSON.String != "" {
			var c imagecost.CostEstimate
			if json.Unmarshal([]byte(costJSON.String), &c) == nil {
				u.Cost = &c
			}
		}
		units = append(units, &u)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, rerr
	}
	return aggregateUnits(units), nil
}

// UnitEditSources holds one unit's decoded edit_sources_json.
type UnitEditSources struct {
	UnitIndex int
	Sources   []map[string]any
}

// ImageJobUnitEditSources reads only edit_sources_json for parentJobID's units, letting mask
// coverage and restore verification answer their questions without a full unit aggregation.
func (s *Store) ImageJobUnitEditSources(ctx context.Context, parentJobID string) ([]UnitEditSources, error) {
	var out []UnitEditSources
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, qerr := conn.QueryContext(
			ctx,
			`SELECT unit_index, edit_sources_json FROM image_job_units WHERE parent_job_id = ? ORDER BY unit_index ASC`,
			parentJobID,
		)
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var (
				idx int
				raw sql.NullString
			)
			if serr := rows.Scan(&idx, &raw); serr != nil {
				return serr
			}
			var sources []map[string]any
			if raw.Valid && raw.String != "" {
				_ = json.Unmarshal([]byte(raw.String), &sources)
			}
			out = append(out, UnitEditSources{UnitIndex: idx, Sources: sources})
		}
		return rows.Err()
	}, db.WithMetricName("image_job_unit_edit_sources"))
	return out, err
}

// GetImageJobUnitDiagnostics reads the units of parentJobID that recorded diagnostics or
// remote checkpoint state, which is all the diagnostics endpoint needs to render.
func (s *Store) GetImageJobUnitDiagnostics(ctx context.Context, parentJobID string) ([]*UnitRecord, error) {
	var out []*UnitRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, qerr := conn.QueryContext(ctx,
			`SELECT unit_id, unit_index, status, stage, message, error, attempts, recovery_count,
				diagnostics_json, remote_json
			FROM image_job_units
			WHERE parent_job_id = ?
			  AND ((diagnostics_json IS NOT NULL AND diagnostics_json != '')
			    OR (remote_json IS NOT NULL AND remote_json != ''))
			ORDER BY unit_index ASC`,
			parentJobID,
		)
		if qerr != nil {
			return qerr
		}
		defer rows.Close()
		for rows.Next() {
			var (
				u                    UnitRecord
				stage, msg, errStr   sql.NullString
				diagJSON, remoteJSON sql.NullString
			)
			if serr := rows.Scan(
				&u.UnitID, &u.UnitIndex, &u.Status, &stage, &msg, &errStr, &u.Attempts,
				&u.RecoveryCount, &diagJSON, &remoteJSON,
			); serr != nil {
				return serr
			}
			u.Stage = nullStrPtr(stage)
			u.Message = nullStrPtr(msg)
			u.Error = nullStrPtr(errStr)
			if diagJSON.Valid && diagJSON.String != "" {
				_ = json.Unmarshal([]byte(diagJSON.String), &u.Diagnostics)
			}
			if remoteJSON.Valid && remoteJSON.String != "" {
				_ = json.Unmarshal([]byte(remoteJSON.String), &u.Remote)
			}
			out = append(out, &u)
		}
		return rows.Err()
	}, db.WithMetricName("get_image_job_unit_diagnostics"))
	return out, err
}

// HasActiveImageJobUnits reports whether any unit of parentJobID is still queued or running,
// so a finishing unit can leave the parent aggregation to the last one that lands.
func (s *Store) HasActiveImageJobUnits(ctx context.Context, parentJobID string) (bool, error) {
	var found bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var one int
		qerr := conn.QueryRowContext(
			ctx,
			`SELECT 1 FROM image_job_units WHERE parent_job_id = ? AND status IN ('queued', 'running') LIMIT 1`,
			parentJobID,
		).Scan(&one)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		return nil
	}, db.WithMetricName("has_active_image_job_units"))
	return found, err
}

// GetGenerateJobWithUnitAggregate reads the parent row and its unit aggregate in one read
// transaction, which is what every parent aggregation needs and previously fetched as two.
func (s *Store) GetGenerateJobWithUnitAggregate(ctx context.Context, parentJobID string) (*JobRecord, *UnitAggregate, error) {
	var parent *JobRecord
	var agg *UnitAggregate
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		row, err := getGenerateJobOnConn(ctx, conn, parentJobID)
		if err != nil || row == nil {
			parent = row
			return err
		}
		parent = row
		agg, err = aggregateUnitsForParentOnConn(ctx, conn, parentJobID)
		return err
	}, db.WithMetricName("get_generate_job_with_unit_aggregate"))
	return parent, agg, err
}

// AggregateImageJobUnits reads and summarizes unit state for parentJobID.
func (s *Store) AggregateImageJobUnits(ctx context.Context, parentJobID string) (*UnitAggregate, error) {
	var agg *UnitAggregate
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var err error
		agg, err = aggregateUnitsForParentOnConn(ctx, conn, parentJobID)
		return err
	}, db.WithMetricName("aggregate_image_job_units"))
	return agg, err
}

// FinalizeParentJobFromUnits atomically reads parent+units, invokes derive, and writes only if parent is still active.
func (s *Store) FinalizeParentJobFromUnits(
	ctx context.Context,
	parentJobID string,
	derive func(cur *JobRecord, agg *UnitAggregate) *JobRecord,
) (*JobRecord, bool, error) {
	var out *JobRecord
	var wrote bool
	var skippedTerminal bool

	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		cur, err := getGenerateJobOnConn(ctx, conn, parentJobID)
		if err != nil || cur == nil {
			return err
		}
		if !ActiveStatuses[cur.Status] {
			skippedTerminal = true
			out = cur
			return nil
		}
		agg, err := aggregateUnitsForParentOnConn(ctx, conn, parentJobID)
		if err != nil {
			return err
		}
		next := derive(cur, agg)
		if next == nil {
			out = cur
			return nil
		}
		next.UpdatedAt = utils.UTCNow(time.Now().UTC())
		updated, aff, err := writeParentUpdate(ctx, conn, next, cur)
		if err != nil {
			return err
		}
		if aff > 0 && !ActiveStatuses[next.Status] {
			if _, rerr := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id = ?`, parentJobID); rerr != nil {
				return rerr
			}
		}
		out = updated
		wrote = aff > 0
		return nil
	}, db.WithCritical(), db.WithMetricName("finalize_parent_job_from_units"))
	if skippedTerminal {
		s.incMetric("image_jobs.parent_write_skipped_terminal", 1)
	}
	return out, wrote, err
}

// TransitionGenerateJobToTerminal applies updates onto an active parent row inside a critical write tx.
func (s *Store) TransitionGenerateJobToTerminal(
	ctx context.Context,
	jobID string,
	apply func(cur *JobRecord) *JobRecord,
) (*JobRecord, bool, error) {
	var out *JobRecord
	var wrote bool
	var skippedTerminal bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		cur, err := getGenerateJobOnConn(ctx, conn, jobID)
		if err != nil || cur == nil {
			return err
		}
		if !ActiveStatuses[cur.Status] {
			skippedTerminal = true
			out = cur
			return nil
		}
		next := apply(cur)
		if next == nil {
			out = cur
			return nil
		}
		next.UpdatedAt = utils.UTCNow(time.Now().UTC())
		updated, aff, err := writeParentUpdate(ctx, conn, next, cur)
		if err != nil {
			return err
		}
		if aff > 0 {
			if _, rerr := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id = ?`, jobID); rerr != nil {
				return rerr
			}
		}
		out = updated
		wrote = aff > 0
		return nil
	}, db.WithCritical(), db.WithMetricName("transition_generate_job_terminal"))
	if skippedTerminal {
		s.incMetric("image_jobs.parent_write_skipped_terminal", 1)
	}
	return out, wrote, err
}

// CancelGenerateJobWithCountsTx atomically cancels active job+units and returns runningCount observed before cancel.
func (s *Store) CancelGenerateJobWithCountsTx(ctx context.Context, jobID, message string) (row *JobRecord, cancelled bool, runningCount int, err error) {
	now := utils.UTCNow(time.Now().UTC())
	var skippedTerminal bool
	err = s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		cur, gerr := getGenerateJobOnConn(ctx, conn, jobID)
		if gerr != nil || cur == nil {
			return gerr
		}
		if !ActiveStatuses[cur.Status] {
			skippedTerminal = true
			row = cur
			return nil
		}
		if qerr := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM image_job_units WHERE parent_job_id = ? AND status = 'running'`, jobID).Scan(&runningCount); qerr != nil {
			return qerr
		}
		if _, uerr := conn.ExecContext(ctx, `
			UPDATE image_job_units
			SET status = 'cancelled', stage = 'cancelled',
				message = 'Generation job cancelled', error = 'Generation job cancelled',
				claimed_by = NULL, claim_token = NULL, claim_expires_at = NULL,
				completed_at = ?, updated_at = ?
			WHERE parent_job_id = ? AND status IN ('queued', 'running')`,
			now, now, jobID,
		); uerr != nil {
			return uerr
		}
		next := *cur
		st := "cancelled"
		next.Status = st
		next.Stage = &st
		next.Message = &message
		next.Error = &message
		next.CompletedAt = &now
		next.UpdatedAt = now
		updated, aff, uerr := writeParentUpdate(ctx, conn, &next, cur)
		if uerr != nil {
			return uerr
		}
		if _, rerr := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id = ?`, jobID); rerr != nil {
			return rerr
		}
		row = updated
		cancelled = aff > 0
		return nil
	}, db.WithCritical(), db.WithMetricName("cancel_generate_job_tx"))
	if skippedTerminal {
		s.incMetric("image_jobs.parent_write_skipped_terminal", 1)
	}
	return row, cancelled, runningCount, err
}

func mapToJobImage(m map[string]any, unitIdx, resIdx int) generation.GenerateJobImage {
	ui := unitIdx
	ri := resIdx
	img := generation.GenerateJobImage{
		UnitIndex:   &ui,
		ResultIndex: &ri,
		Diagnostics: []string{},
	}
	if v, ok := m["image_id"].(string); ok {
		img.ImageID = v
	}
	if v, ok := m["image_url"].(string); ok {
		img.ImageURL = v
	}
	if v, ok := m["filename"].(string); ok {
		img.Filename = v
	}
	if v := optIntFromAny(m["image_width"]); v != nil {
		img.ImageWidth = v
	}
	if v := optIntFromAny(m["image_height"]); v != nil {
		img.ImageHeight = v
	}
	if v, ok := m["sent_prompt"].(string); ok && v != "" {
		img.SentPrompt = &v
	}
	if v, ok := m["revised_prompt"].(string); ok && v != "" {
		img.RevisedPrompt = &v
	}
	if v, ok := m["reported_size"].(string); ok && v != "" {
		img.ReportedSize = &v
	}
	if v, ok := m["reported_quality"].(string); ok && v != "" {
		img.ReportedQuality = &v
	}
	if v := optIntFromAny(m["upstream_duration_ms"]); v != nil {
		img.UpstreamDurationMs = v
	}
	if v, ok := m["chroma_status"].(string); ok && v != "" {
		img.ChromaStatus = &v
	}
	if arr, ok := m["diagnostics"].([]any); ok {
		diags := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				diags = append(diags, s)
			}
		}
		img.Diagnostics = diags
	}
	if v, ok := m["paste_back"].(string); ok && v != "" {
		img.PasteBack = &v
	}
	if f, ok := m["paste_back_scale"].(float64); ok {
		img.PasteBackScale = &f
	}
	return img
}

func optIntFromAny(v any) *int {
	switch x := v.(type) {
	case float64:
		i := int(x)
		return &i
	case int:
		i := x
		return &i
	case int64:
		i := int(x)
		return &i
	}
	return nil
}
