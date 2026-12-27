package imagejobs

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// Store provides SQLite persistence for generate_jobs, image_job_units, and edit_source_reservations.
type Store struct {
	db      *db.DB
	metrics *observability.MetricsStore
	batcher *ProgressBatcher
}

// NewStore creates an imagejobs Store.
func NewStore(database *db.DB, metrics *observability.MetricsStore) *Store {
	s := &Store{db: database, metrics: metrics}
	s.batcher = NewProgressBatcher(s, progressBatchWindow(database), defaultProgressMaxBatch)
	return s
}

// progressBatchWindow resolves the group-commit coalesce window cap from
// config. It is read once at construction: the supported 0.25/0.5/2 ms set
// is snapped at load, and the default keeps the pre-P1-8 fixed window.
func progressBatchWindow(database *db.DB) time.Duration {
	if database == nil {
		return defaultProgressBatchWindow
	}
	cfg := database.Config()
	if cfg == nil || cfg.GoProgressGroupCommitWindowMs <= 0 {
		return defaultProgressBatchWindow
	}
	return time.Duration(cfg.GoProgressGroupCommitWindowMs * float64(time.Millisecond))
}

func (s *Store) incMetric(name string, delta int64) {
	if s.metrics != nil && delta > 0 {
		s.metrics.Increment(name, delta)
	}
}

func upsertGenerateJobOnConn(ctx context.Context, conn *sql.Conn, job *JobRecord) (int64, error) {
	phSQL := strings.Repeat("?,", len(generateJobColumns)-1) + "?"
	updParts := make([]string, 0, len(generateJobColumns)-1)
	for _, col := range generateJobColumns {
		if col == "job_id" {
			continue
		}
		if col == "webhook_url" {
			updParts = append(updParts, "webhook_url = COALESCE(excluded.webhook_url, generate_jobs.webhook_url)")
		} else {
			updParts = append(updParts, col+" = excluded."+col)
		}
	}
	sqlStr := `INSERT INTO generate_jobs (` + generateJobColumnsSQL + `) VALUES (` + phSQL + `)
		ON CONFLICT(job_id) DO UPDATE SET ` + strings.Join(updParts, ", ") + `
		WHERE generate_jobs.status IN ('queued', 'running')`
	res, err := conn.ExecContext(ctx, sqlStr, job.sqlValues()...)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	if !ActiveStatuses[job.Status] {
		if _, rerr := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id = ?`, job.JobID); rerr != nil {
			return affected, rerr
		}
	}
	return affected, nil
}

// updateGenerateJobOnConn writes every parent column from job and returns the affected count.
func updateGenerateJobOnConn(ctx context.Context, conn *sql.Conn, job *JobRecord) (int64, error) {
	job.normalize()
	vals := job.sqlValues()
	setParts := make([]string, 0, len(generateJobColumns)-1)
	args := make([]any, 0, len(generateJobColumns))
	for i, col := range generateJobColumns {
		if col == "job_id" {
			continue
		}
		setParts = append(setParts, col+" = ?")
		args = append(args, vals[i])
	}
	args = append(args, job.JobID)
	res, err := conn.ExecContext(
		ctx,
		`UPDATE generate_jobs SET `+strings.Join(setParts, ", ")+` WHERE job_id = ? AND status IN ('queued', 'running')`,
		args...,
	)
	if err != nil {
		return 0, err
	}
	aff, _ := res.RowsAffected()
	return aff, nil
}

// writeParentUpdate persists next and returns the row callers should publish. The update
// statement sets every column from next inside this write transaction, so re-reading the row
// only repeated a full 47-column scan (and its JSON decodes) on every parent write; fallback is
// the row read at the start of the transaction when the guarded update matched nothing.
func writeParentUpdate(ctx context.Context, conn *sql.Conn, next, fallback *JobRecord) (*JobRecord, int64, error) {
	aff, err := updateGenerateJobOnConn(ctx, conn, next)
	if err != nil {
		return nil, 0, err
	}
	if aff == 0 {
		return fallback, 0, nil
	}
	return next, aff, nil
}

func getGenerateJobOnConn(ctx context.Context, conn *sql.Conn, jobID string) (*JobRecord, error) {
	row := conn.QueryRowContext(ctx, `SELECT `+generateJobColumnsSQL+` FROM generate_jobs WHERE job_id = ?`, jobID)
	rec, err := scanJobRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

// UpsertGenerateJobGuarded writes job only if creating a new row or updating an active row.
func (s *Store) UpsertGenerateJobGuarded(ctx context.Context, job *JobRecord) (*JobRecord, bool, error) {
	var wrote bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		aff, err := upsertGenerateJobOnConn(ctx, conn, job)
		if err != nil {
			return err
		}
		wrote = aff > 0
		return nil
	}, db.WithMetricName("upsert_generate_job"))
	if err != nil {
		return job, false, err
	}
	if !wrote {
		s.incMetric("image_jobs.parent_write_skipped_terminal", 1)
	}
	return job, wrote, nil
}

// GetGenerateJob reads one generate_jobs row by jobID.
func (s *Store) GetGenerateJob(ctx context.Context, jobID string) (*JobRecord, error) {
	var out *JobRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var err error
		out, err = getGenerateJobOnConn(ctx, conn, jobID)
		return err
	}, db.WithMetricName("get_generate_job"))
	return out, err
}

// GetGenerateJobsByIDs batch fetches jobs keyed by job_id.
func (s *Store) GetGenerateJobsByIDs(ctx context.Context, jobIDs []string) (map[string]*JobRecord, error) {
	uniq := db.UniqueSQLiteValues(jobIDs)
	out := make(map[string]*JobRecord, len(uniq))
	if len(uniq) == 0 {
		return out, nil
	}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		for _, chunk := range db.IterSQLiteInChunks(uniq, db.DefaultInClauseChunkSize) {
			ph := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			rows, err := conn.QueryContext(ctx, `SELECT `+generateJobColumnsSQL+` FROM generate_jobs WHERE job_id IN (`+ph+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				rec, serr := scanJobRecord(rows)
				if serr != nil {
					_ = rows.Close()
					return serr
				}
				out[rec.JobID] = rec
			}
			if rerr := rows.Err(); rerr != nil {
				_ = rows.Close()
				return rerr
			}
			_ = rows.Close()
		}
		return nil
	}, db.WithMetricName("get_generate_jobs_by_ids"))
	return out, err
}

// PopGenerateJobWebhook atomically reads and clears webhook_url for one-shot delivery.
func (s *Store) PopGenerateJobWebhook(ctx context.Context, jobID string) (string, error) {
	var popped string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var wh sql.NullString
		err := conn.QueryRowContext(ctx, `SELECT webhook_url FROM generate_jobs WHERE job_id = ?`, jobID).Scan(&wh)
		if errors.Is(err, sql.ErrNoRows) || !wh.Valid || wh.String == "" {
			return nil
		}
		if err != nil {
			return err
		}
		res, err := conn.ExecContext(
			ctx,
			`UPDATE generate_jobs SET webhook_url = NULL WHERE job_id = ? AND webhook_url = ?`,
			jobID, wh.String,
		)
		if err != nil {
			return err
		}
		if aff, _ := res.RowsAffected(); aff > 0 {
			popped = wh.String
		}
		return nil
	}, db.WithMetricName("pop_generate_job_webhook"))
	return popped, err
}

// GetGenerateSSEEdges reads list (rowCount, maxUpdatedAt) and per-job updated_at edges on one read connection.
func (s *Store) GetGenerateSSEEdges(
	ctx context.Context,
	listStatuses []string,
	jobIDs []string,
	includeListEdge bool,
) (rowCount int, maxUpdatedAt string, jobEdges map[string]string, err error) {
	jobEdges = make(map[string]string)
	err = s.db.Read(ctx, func(conn *sql.Conn) error {
		if includeListEdge {
			sqlStr := `SELECT COUNT(*), COALESCE(MAX(updated_at), '') FROM generate_jobs`
			var args []any
			if len(listStatuses) > 0 {
				uniq := db.UniqueSQLiteValues(listStatuses)
				sort.Strings(uniq)
				sqlStr += ` WHERE status IN (` + strings.Repeat("?,", len(uniq)-1) + `?` + `)`
				for _, st := range uniq {
					args = append(args, st)
				}
			}
			var rc int64
			var mu string
			if qerr := conn.QueryRowContext(ctx, sqlStr, args...).Scan(&rc, &mu); qerr != nil {
				return qerr
			}
			rowCount = int(rc)
			maxUpdatedAt = mu
		}
		uniqIDs := db.UniqueSQLiteValues(jobIDs)
		if len(uniqIDs) > 0 {
			for _, chunk := range db.IterSQLiteInChunks(uniqIDs, db.DefaultInClauseChunkSize) {
				ph := strings.Repeat("?,", len(chunk)-1) + "?"
				args := make([]any, len(chunk))
				for i, id := range chunk {
					args[i] = id
				}
				rows, qerr := conn.QueryContext(ctx, `SELECT job_id, updated_at FROM generate_jobs WHERE job_id IN (`+ph+`)`, args...)
				if qerr != nil {
					return qerr
				}
				for rows.Next() {
					var id, upd string
					if serr := rows.Scan(&id, &upd); serr != nil {
						_ = rows.Close()
						return serr
					}
					jobEdges[id] = upd
				}
				_ = rows.Close()
			}
		}
		return nil
	}, db.WithMetricName("get_generate_sse_edges"))
	return rowCount, maxUpdatedAt, jobEdges, err
}

// ListGenerateJobs lists generate_jobs ordered by updated_at DESC, job_id DESC with optional keyset/offset seek.
func (s *Store) ListGenerateJobs(ctx context.Context, statuses []string, limit, offset int, beforeUpdatedAt, beforeJobID string) ([]*JobRecord, error) {
	if offset < 0 {
		offset = 0
	}
	seekUpd := strings.TrimSpace(beforeUpdatedAt)
	seekID := strings.TrimSpace(beforeJobID)
	if (seekUpd == "") != (seekID == "") {
		seekUpd, seekID = "", ""
	}
	uniqStatuses := db.UniqueSQLiteValues(statuses)
	sort.Strings(uniqStatuses)

	buildWhere := func(sUpd, sID string) (string, []any) {
		var where []string
		var args []any
		if len(uniqStatuses) > 0 {
			where = append(where, `status IN (`+strings.Repeat("?,", len(uniqStatuses)-1)+`?)`)
			for _, st := range uniqStatuses {
				args = append(args, st)
			}
		}
		if sUpd != "" && sID != "" {
			where = append(where, `(updated_at < ? OR (updated_at = ? AND job_id < ?))`)
			args = append(args, sUpd, sUpd, sID)
		}
		if len(where) == 0 {
			return "", nil
		}
		return ` WHERE ` + strings.Join(where, " AND "), args
	}

	queryRows := func(conn *sql.Conn, lim *int, sUpd, sID string) ([]*JobRecord, error) {
		where, args := buildWhere(sUpd, sID)
		q := `SELECT ` + generateJobColumnsSQL + ` FROM generate_jobs` + where + ` ORDER BY updated_at DESC, job_id DESC`
		if lim != nil {
			q += ` LIMIT ?`
			args = append(args, *lim)
		}
		rows, err := conn.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []*JobRecord
		for rows.Next() {
			rec, serr := scanJobRecord(rows)
			if serr != nil {
				return nil, serr
			}
			out = append(out, rec)
		}
		return out, rows.Err()
	}

	// seekAnchor resolves the anchor row for an offset skip with a two-column
	// projection. skip is the number of rows to discard, so the anchor is the
	// row at index skip-1: the keyset predicate below is strict and would drop
	// the anchor itself. The previous implementation walked those rows in
	// 500-row batches through the full job projection, decoding 47 columns and
	// 5+ JSON documents per row only to read its (updated_at, job_id).
	seekAnchor := func(conn *sql.Conn, skip int, sUpd, sID string) (string, string, bool, error) {
		where, args := buildWhere(sUpd, sID)
		q := `SELECT updated_at, job_id FROM generate_jobs` + where + ` ORDER BY updated_at DESC, job_id DESC LIMIT 1 OFFSET ?`
		args = append(args, skip)
		var upd, id string
		err := conn.QueryRowContext(ctx, q, args...).Scan(&upd, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", false, nil
		}
		if err != nil {
			return "", "", false, err
		}
		return upd, id, true, nil
	}

	var out []*JobRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		if offset > 0 {
			upd, id, ok, qerr := seekAnchor(conn, offset-1, seekUpd, seekID)
			if qerr != nil {
				return qerr
			}
			if !ok {
				out = []*JobRecord{}
				return nil
			}
			seekUpd, seekID = upd, id
		}
		var limPtr *int
		if limit > 0 {
			limPtr = &limit
		}
		var err error
		out, err = queryRows(conn, limPtr, seekUpd, seekID)
		return err
	}, db.WithMetricName("list_generate_jobs"))
	if err == nil && out == nil {
		out = []*JobRecord{}
	}
	return out, err
}

// sqlInPlaceholders renders n bind placeholders for an IN (...) list.
func sqlInPlaceholders(n int) string {
	return strings.Repeat("?,", n-1) + "?"
}

// deleteGenerateJobChildrenOnConn removes reservations and units for jobIDs in
// set operations, one statement per chunk instead of two per job.
func deleteGenerateJobChildrenOnConn(ctx context.Context, conn *sql.Conn, jobIDs []string) error {
	for _, chunk := range db.IterSQLiteInChunks(jobIDs, db.DefaultInClauseChunkSize) {
		ph := sqlInPlaceholders(len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM image_job_units WHERE parent_job_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// deleteGenerateJobsCascadeOnConn removes reservations, units, and the job rows
// themselves in set operations per chunk.
func deleteGenerateJobsCascadeOnConn(ctx context.Context, conn *sql.Conn, jobIDs []string) error {
	if err := deleteGenerateJobChildrenOnConn(ctx, conn, jobIDs); err != nil {
		return err
	}
	for _, chunk := range db.IterSQLiteInChunks(jobIDs, db.DefaultInClauseChunkSize) {
		ph := sqlInPlaceholders(len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM generate_jobs WHERE job_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// ClearGenerateJobHistory deletes non-active jobs, their units, reservations, and persisted masks.
func (s *Store) ClearGenerateJobHistory(ctx context.Context) (int, error) {
	cfg := s.db.Config()
	var deleted int
	var jobIDs []string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `SELECT job_id FROM generate_jobs WHERE status NOT IN ('queued', 'running')`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				_ = rows.Close()
				return serr
			}
			jobIDs = append(jobIDs, id)
		}
		_ = rows.Close()
		if len(jobIDs) == 0 {
			return nil
		}
		if err := deleteGenerateJobChildrenOnConn(ctx, conn, jobIDs); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `DELETE FROM generate_jobs WHERE status NOT IN ('queued', 'running')`)
		if err != nil {
			return err
		}
		aff, _ := res.RowsAffected()
		deleted = int(aff)
		return nil
	}, db.WithMetricName("clear_generate_job_history"))
	if err != nil {
		return 0, err
	}
	if cfg != nil {
		deletePersistedMasksForJobs(cfg.MasksDir, jobIDs)
	}
	return deleted, nil
}

// TrimGenerateJobs deletes oldest terminal jobs beyond maxJobs and cleans their persisted masks.
//
// Duplicate settlement-time invocations are merged cheaply: a count read skips
// the write transaction entirely while the table sits at or under the cap, so
// a recent trim makes the following ones no-ops unless the count has climbed
// back over the cap. The authoritative excess recomputation and row selection
// happen inside ONE write transaction: counting outside it and deleting by
// the stale delta let concurrent completions or deletions trim more history
// than the excess. Active (queued/running) rows are never selected.
func (s *Store) TrimGenerateJobs(ctx context.Context, maxJobs int) error {
	if s == nil || s.db == nil || maxJobs <= 0 {
		return nil
	}
	cfg := s.db.Config()

	// Cheap pre-filter merging duplicate settlement invocations: skip the
	// write transaction entirely while the table sits at or under the cap
	// (a recent trim makes the following calls no-ops). When it shows an
	// excess, the write transaction recomputes everything authoritatively.
	var preCount int
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM generate_jobs`).Scan(&preCount)
	}, db.WithMetricName("count_generate_jobs"))
	if err != nil {
		return err
	}
	if preCount <= maxJobs {
		return nil
	}

	var jobIDs []string
	err = s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		jobIDs = jobIDs[:0]
		var total int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM generate_jobs`).Scan(&total); err != nil {
			return err
		}
		if total <= maxJobs {
			return nil
		}
		rows, qerr := conn.QueryContext(
			ctx,
			`SELECT job_id FROM generate_jobs WHERE status NOT IN ('queued', 'running') ORDER BY updated_at ASC, created_at ASC LIMIT ?`,
			total-maxJobs,
		)
		if qerr != nil {
			return qerr
		}
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				_ = rows.Close()
				return serr
			}
			jobIDs = append(jobIDs, id)
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return rerr
		}
		_ = rows.Close()
		return deleteGenerateJobsCascadeOnConn(ctx, conn, jobIDs)
	}, db.WithMetricName("trim_generate_jobs"))
	if err != nil {
		return err
	}
	if cfg != nil {
		deletePersistedMasksForJobs(cfg.MasksDir, jobIDs)
	}
	return nil
}

// ListPersistedMaskJobStems returns the set of PNG filename stems expected in MASKS_DIR
// for generate_jobs with mask_applied = 1 or markup_applied = 1.
func (s *Store) ListPersistedMaskJobStems(ctx context.Context) (map[string]bool, error) {
	stems := make(map[string]bool)
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT job_id, mask_applied, markup_applied
			 FROM generate_jobs
			 WHERE mask_applied = 1 OR markup_applied = 1`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var jobID string
			var maskApp, markupApp sql.NullInt64
			if err := rows.Scan(&jobID, &maskApp, &markupApp); err != nil {
				return err
			}
			if maskApp.Valid && maskApp.Int64 != 0 {
				stems[jobID] = true
			}
			if markupApp.Valid && markupApp.Int64 != 0 {
				stems[jobID+"-markup"] = true
			}
		}
		return rows.Err()
	}, db.WithMetricName("list_persisted_mask_job_ids"))
	if err != nil {
		return nil, err
	}
	return stems, nil
}

// ReleaseEditSourceReservation deletes any reservation for jobID and returns its prior byte count.
func (s *Store) ReleaseEditSourceReservation(ctx context.Context, jobID string) (int64, error) {
	var released int64
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var bc int64
		err := conn.QueryRowContext(ctx, `SELECT byte_count FROM edit_source_reservations WHERE job_id = ?`, jobID).Scan(&bc)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id = ?`, jobID); err != nil {
			return err
		}
		released = bc
		return nil
	}, db.WithMetricName("release_edit_source_reservation"))
	return released, err
}

// EditUploadReservationPrefix marks pre-enqueue staging reservations held while
// an edit multipart request is parsed and validated (P1-10). Job IDs are
// UUIDv4 (media.GenerateImageID) and never carry this prefix, so a GLOB on it
// separates upload reservations from formal job reservations.
const EditUploadReservationPrefix = "upload-"

// EditUploadReservationTTL bounds how long a crashed upload's reservation row
// may keep holding budget before the stale sweep deletes it. It mirrors the
// staged-file retention window in services.CleanupStaleEditSources.
const EditUploadReservationTTL = 2 * time.Hour

// Edit upload reservation admission reasons, mirroring the gallery import
// reservation's reserved/reason contract.
const (
	EditUploadReasonReserved        = "reserved"
	EditUploadReasonTooLarge        = "too_large"
	EditUploadReasonTempSpaceFull   = "temp_space"
	EditUploadReasonTooManyInFlight = "too_many"
	EditUploadReasonInvalid         = "invalid"
)

func isEditUploadReservationID(id string) bool {
	return strings.HasPrefix(id, EditUploadReservationPrefix)
}

// purgeStaleEditUploadReservationsOnConn deletes upload reservation rows whose
// created_at is older than the TTL. Rows for enqueued jobs are never prefixed
// and are released by terminal settlement instead.
func purgeStaleEditUploadReservationsOnConn(ctx context.Context, conn *sql.Conn, cutoff string) error {
	if _, err := conn.ExecContext(
		ctx,
		`DELETE FROM edit_source_reservations WHERE job_id GLOB ? AND created_at < ?`,
		EditUploadReservationPrefix+"*", cutoff,
	); err != nil {
		return err
	}
	return nil
}

// AcquireEditUploadReservation reserves staging bytes for one in-flight edit
// upload before any temp file is written (P1-10). maxPendingBytes caps the
// combined outstanding bytes of in-flight validating requests and enqueued
// jobs' formal reservations; a request whose own reservation can never fit is
// reported as "too_large" while contention with current usage is reported as
// "temp_space". maxInFlight caps the number of concurrent validating requests.
// byteCount is an initial estimate (e.g. clamped Content-Length): streamed
// bytes are counted and correct it via SetEditUploadReservationSize.
func (s *Store) AcquireEditUploadReservation(
	ctx context.Context,
	reservationID string,
	byteCount, maxPendingBytes int64,
	maxInFlight int,
	now time.Time,
) (bool, string, error) {
	normID := strings.TrimSpace(reservationID)
	if normID == "" || !isEditUploadReservationID(normID) || byteCount < 0 {
		return false, EditUploadReasonInvalid, nil
	}
	nowStr := utils.UTCNow(now)
	cutoff := utils.UTCNow(now.Add(-EditUploadReservationTTL))
	unlimited := maxPendingBytes <= 0
	inFlightLimit := max(1, maxInFlight)

	var reserved bool
	var reason string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := purgeStaleEditUploadReservationsOnConn(ctx, conn, cutoff); err != nil {
			return err
		}
		if !unlimited {
			var totalBytes int64
			if err := conn.QueryRowContext(
				ctx,
				`SELECT COALESCE(SUM(byte_count), 0) FROM edit_source_reservations`,
			).Scan(&totalBytes); err != nil {
				return err
			}
			if byteCount > maxPendingBytes {
				reserved = false
				reason = EditUploadReasonTooLarge
				return nil
			}
			if totalBytes+byteCount > maxPendingBytes {
				reserved = false
				reason = EditUploadReasonTempSpaceFull
				return nil
			}
		}
		var inFlight int64
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM edit_source_reservations WHERE job_id GLOB ?`,
			EditUploadReservationPrefix+"*",
		).Scan(&inFlight); err != nil {
			return err
		}
		if int64(inFlightLimit) <= inFlight {
			reserved = false
			reason = EditUploadReasonTooManyInFlight
			return nil
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO edit_source_reservations (job_id, byte_count, created_at, updated_at)
			 VALUES (?, ?, ?, ?)`,
			normID, byteCount, nowStr, nowStr,
		); err != nil {
			return err
		}
		reserved = true
		reason = EditUploadReasonReserved
		return nil
	}, db.WithMetricName("acquire_edit_upload_reservation"))
	return reserved, reason, err
}

// SetEditUploadReservationSize corrects a live upload reservation to the
// received byte count (P1-10). Growing re-verifies the pending-byte budget
// inside the write transaction; shrinking is unconditional so the final
// correction to actual staged size never fails.
func (s *Store) SetEditUploadReservationSize(
	ctx context.Context,
	reservationID string,
	byteCount, maxPendingBytes int64,
	now time.Time,
) (bool, string, error) {
	normID := strings.TrimSpace(reservationID)
	if normID == "" || !isEditUploadReservationID(normID) || byteCount < 0 {
		return false, EditUploadReasonInvalid, nil
	}
	nowStr := utils.UTCNow(now)
	cutoff := utils.UTCNow(now.Add(-EditUploadReservationTTL))
	unlimited := maxPendingBytes <= 0

	var ok bool
	var reason string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := purgeStaleEditUploadReservationsOnConn(ctx, conn, cutoff); err != nil {
			return err
		}
		var current int64
		err := conn.QueryRowContext(
			ctx,
			`SELECT byte_count FROM edit_source_reservations WHERE job_id = ?`,
			normID,
		).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			ok = false
			reason = EditUploadReasonInvalid
			return nil
		}
		if err != nil {
			return err
		}
		if byteCount > current && !unlimited {
			if byteCount > maxPendingBytes {
				ok = false
				reason = EditUploadReasonTooLarge
				return nil
			}
			var totalBytes int64
			if err := conn.QueryRowContext(
				ctx,
				`SELECT COALESCE(SUM(byte_count), 0) FROM edit_source_reservations`,
			).Scan(&totalBytes); err != nil {
				return err
			}
			if totalBytes-current+byteCount > maxPendingBytes {
				ok = false
				reason = EditUploadReasonTempSpaceFull
				return nil
			}
		}
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE edit_source_reservations SET byte_count = ?, updated_at = ? WHERE job_id = ?`,
			byteCount, nowStr, normID,
		); err != nil {
			return err
		}
		ok = true
		reason = EditUploadReasonReserved
		return nil
	}, db.WithMetricName("set_edit_upload_reservation_size"))
	return ok, reason, err
}

// CleanupStaleEditUploadReservations deletes upload reservation rows older
// than ttl. Enqueued jobs' formal reservations are not prefixed and survive.
func (s *Store) CleanupStaleEditUploadReservations(ctx context.Context, ttl time.Duration, now time.Time) (int64, error) {
	cutoff := utils.UTCNow(now.Add(-ttl))
	var removed int64
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`DELETE FROM edit_source_reservations WHERE job_id GLOB ? AND created_at < ?`,
			EditUploadReservationPrefix+"*", cutoff,
		)
		if err != nil {
			return err
		}
		removed, _ = res.RowsAffected()
		return nil
	}, db.WithMetricName("cleanup_stale_edit_upload_reservations"))
	return removed, err
}

// EnqueueImageJobOption adjusts optional EnqueueImageJob behavior.
type EnqueueImageJobOption func(*enqueueImageJobOptions)

type enqueueImageJobOptions struct {
	editUploadHandoffID string
	transactionHooks    []EnqueueTransactionHook
}

// EnqueueTransactionHook runs inside the enqueue SQLite transaction. Returning
// an error rolls back the parent job, units, and reservation changes together.
type EnqueueTransactionHook func(ctx context.Context, conn *sql.Conn, job *JobRecord) error

// WithEnqueueTransactionHook adds work that must commit atomically with the job.
func WithEnqueueTransactionHook(hook EnqueueTransactionHook) EnqueueImageJobOption {
	return func(o *enqueueImageJobOptions) {
		if hook != nil {
			o.transactionHooks = append(o.transactionHooks, hook)
		}
	}
}

// WithEditUploadHandoff releases the pre-enqueue upload reservation with the
// given ID inside the enqueue transaction (P1-10), so its staged bytes move
// from in-flight validation accounting to the formal edit_source reservation
// atomically: no window exists where the bytes are counted twice or not at all.
func WithEditUploadHandoff(reservationID string) EnqueueImageJobOption {
	return func(o *enqueueImageJobOptions) { o.editUploadHandoffID = reservationID }
}

// EnqueueImageJob atomically validates capacity & edit-source byte budgets, upserts the parent job, and inserts imageUnits.
func (s *Store) EnqueueImageJob(
	ctx context.Context,
	parent *JobRecord,
	operation string,
	request map[string]any,
	imageUnits int,
	apiPresetID, apiPresetName, apiPath string,
	editSources []map[string]any,
	pendingEditSourceBytes int64,
	maxActiveJobs, maxQueuedJobs int,
	maxPendingEditSourceBytes int64,
	opts ...EnqueueImageJobOption,
) (*JobRecord, []*UnitRecord, error) {
	var o enqueueImageJobOptions
	for _, opt := range opts {
		opt(&o)
	}
	if imageUnits < 1 {
		imageUnits = 1
	}
	if maxActiveJobs < 1 {
		maxActiveJobs = 1
	}
	if maxQueuedJobs < 0 {
		maxQueuedJobs = 0
	}
	capacity := int64(maxActiveJobs + maxQueuedJobs)
	now := utils.UTCNow(time.Now().UTC())
	if editSources == nil {
		editSources = []map[string]any{}
	}

	// All units carry identical request content (n forced to 1) and edit
	// sources: build the map once and pre-encode the two shared JSON columns
	// a single time instead of cloning and marshalling per unit.
	unitReq := make(map[string]any, len(request)+1)
	for k, v := range request {
		unitReq[k] = v
	}
	unitReq["n"] = 1
	reqJSON := marshalJSONDefault(unitReq, "{}")
	editJSON := marshalJSONDefault(editSources, "[]")

	units := make([]*UnitRecord, 0, imageUnits)
	for i := 0; i < imageUnits; i++ {
		pid, pname, ap := apiPresetID, apiPresetName, apiPath
		st, msg := "queued", "Queued image unit"
		units = append(units, &UnitRecord{
			UnitID:        media.GenerateImageID(),
			ParentJobID:   parent.JobID,
			Operation:     operation,
			UnitIndex:     i,
			Status:        "queued",
			Stage:         &st,
			Message:       &msg,
			CreatedAt:     now,
			UpdatedAt:     now,
			Request:       unitReq,
			EditSources:   editSources,
			APIPresetID:   &pid,
			APIPresetName: &pname,
			APIPath:       &ap,
			Attempts:      0,
		})
	}

	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var runningCnt, queuedCnt int64
		if err := conn.QueryRowContext(ctx, `
			SELECT
				COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END), 0)
			FROM image_job_units
			WHERE status IN ('queued', 'running')`).Scan(&runningCnt, &queuedCnt); err != nil {
			return err
		}
		if runningCnt+queuedCnt+int64(len(units)) > capacity {
			return ErrImageJobQueueFull
		}

		// Atomic handoff (P1-10): release the pre-enqueue upload reservation
		// inside this transaction so its staged bytes move from in-flight
		// validation accounting to the formal reservation below without a
		// gap where they are counted twice or not at all.
		if o.editUploadHandoffID != "" {
			if _, err := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id = ?`, o.editUploadHandoffID); err != nil {
				return err
			}
		}

		var existingBytes int64
		_ = conn.QueryRowContext(ctx, `SELECT byte_count FROM edit_source_reservations WHERE job_id = ?`, parent.JobID).Scan(&existingBytes)
		var totalReserved int64
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(SUM(byte_count), 0) FROM edit_source_reservations`).Scan(&totalReserved); err != nil {
			return err
		}
		if pendingEditSourceBytes > 0 && maxPendingEditSourceBytes > 0 && totalReserved-existingBytes+pendingEditSourceBytes > maxPendingEditSourceBytes {
			return ErrEditSourceQueueFull
		}

		if _, err := upsertGenerateJobOnConn(ctx, conn, parent); err != nil {
			return err
		}
		if pendingEditSourceBytes > 0 {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO edit_source_reservations (job_id, byte_count, created_at, updated_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(job_id) DO UPDATE SET
					byte_count = excluded.byte_count,
					updated_at = excluded.updated_at`,
				parent.JobID, pendingEditSourceBytes, now, now,
			); err != nil {
				return err
			}
		} else if existingBytes > 0 {
			if _, err := conn.ExecContext(ctx, `DELETE FROM edit_source_reservations WHERE job_id = ?`, parent.JobID); err != nil {
				return err
			}
		}

		phSQL := strings.Repeat("?,", len(imageJobUnitColumns)-1) + "?"
		stmt, err := conn.PrepareContext(ctx, `INSERT INTO image_job_units (`+imageJobUnitColumnsSQL+`) VALUES (`+phSQL+`)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, u := range units {
			if _, err := stmt.ExecContext(ctx, u.sqlValues(reqJSON, editJSON)...); err != nil {
				return err
			}
		}
		for _, hook := range o.transactionHooks {
			if err := hook(ctx, conn, parent); err != nil {
				return err
			}
		}
		return nil
	}, db.WithMetricName("enqueue_image_job"))
	if err != nil {
		return nil, nil, err
	}
	return parent, units, nil
}
