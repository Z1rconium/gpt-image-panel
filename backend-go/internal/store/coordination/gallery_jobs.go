package coordination

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const galleryJobColumnsSQL = `job_id, kind, status, stage, message, progress, filename, download_url, path,
	requested_count, processed_count, exported_count, missing_count, total_count, compared_count,
	uploaded_count, pending_upload_count, skipped_existing_count, missing_local_count, failed_count,
	bytes_total, bytes_written, bytes_uploaded, created_at, started_at, completed_at, updated_at,
	error, lease_owner, lease_expires_at, payload_json`

// GalleryJob mirrors one row in the SQLite gallery_jobs table plus decoded Payload map.
type GalleryJob struct {
	JobID                string
	Kind                 string
	Status               string
	Stage                *string
	Message              *string
	Progress             int
	Filename             *string
	DownloadURL          *string
	Path                 *string
	RequestedCount       int64
	ProcessedCount       int64
	ExportedCount        int64
	MissingCount         int64
	TotalCount           int64
	ComparedCount        int64
	UploadedCount        int64
	PendingUploadCount   int64
	SkippedExistingCount int64
	MissingLocalCount    int64
	FailedCount          int64
	BytesTotal           int64
	BytesWritten         int64
	BytesUploaded        int64
	CreatedAt            string
	StartedAt            *string
	CompletedAt          *string
	UpdatedAt            string
	Error                *string
	LeaseOwner           *string
	LeaseExpiresAt       *string
	Payload              map[string]any
}

func scanGalleryJob(scanner interface{ Scan(...any) error }) (*GalleryJob, error) {
	var j GalleryJob
	var stage, msg, filename, dlURL, path, startedAt, completedAt, errStr, leaseOwner, leaseExp, payloadJSON sql.NullString
	err := scanner.Scan(
		&j.JobID,
		&j.Kind,
		&j.Status,
		&stage,
		&msg,
		&j.Progress,
		&filename,
		&dlURL,
		&path,
		&j.RequestedCount,
		&j.ProcessedCount,
		&j.ExportedCount,
		&j.MissingCount,
		&j.TotalCount,
		&j.ComparedCount,
		&j.UploadedCount,
		&j.PendingUploadCount,
		&j.SkippedExistingCount,
		&j.MissingLocalCount,
		&j.FailedCount,
		&j.BytesTotal,
		&j.BytesWritten,
		&j.BytesUploaded,
		&j.CreatedAt,
		&startedAt,
		&completedAt,
		&j.UpdatedAt,
		&errStr,
		&leaseOwner,
		&leaseExp,
		&payloadJSON,
	)
	if err != nil {
		return nil, err
	}
	j.Stage = nullStringPtr(stage)
	j.Message = nullStringPtr(msg)
	j.Filename = nullStringPtr(filename)
	j.DownloadURL = nullStringPtr(dlURL)
	j.Path = nullStringPtr(path)
	j.StartedAt = nullStringPtr(startedAt)
	j.CompletedAt = nullStringPtr(completedAt)
	j.Error = nullStringPtr(errStr)
	j.LeaseOwner = nullStringPtr(leaseOwner)
	j.LeaseExpiresAt = nullStringPtr(leaseExp)
	j.Payload = decodeJSONDict(payloadJSON.String)
	return &j, nil
}

func nullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func decodeJSONDict(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func encodePayloadJSON(p map[string]any) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	b, err := utils.MarshalNoEscapeHTML(p)
	if err != nil {
		return sql.NullString{}
	}
	return sql.NullString{String: string(b), Valid: true}
}

func insertGalleryJobOnConn(ctx context.Context, conn *sql.Conn, job *GalleryJob, now time.Time) error {
	nowStr := utils.UTCNow(now)
	if job.Status == "" {
		job.Status = "queued"
	}
	if job.CreatedAt == "" {
		job.CreatedAt = nowStr
	}
	if job.UpdatedAt == "" {
		job.UpdatedAt = nowStr
	}
	if job.Payload == nil {
		job.Payload = map[string]any{}
	}
	payloadNull := encodePayloadJSON(job.Payload)
	_, err := conn.ExecContext(
		ctx,
		`INSERT INTO gallery_jobs (`+galleryJobColumnsSQL+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		job.JobID,
		job.Kind,
		job.Status,
		job.Stage,
		job.Message,
		max(0, job.Progress),
		job.Filename,
		job.DownloadURL,
		job.Path,
		max(int64(0), job.RequestedCount),
		max(int64(0), job.ProcessedCount),
		max(int64(0), job.ExportedCount),
		max(int64(0), job.MissingCount),
		max(int64(0), job.TotalCount),
		max(int64(0), job.ComparedCount),
		max(int64(0), job.UploadedCount),
		max(int64(0), job.PendingUploadCount),
		max(int64(0), job.SkippedExistingCount),
		max(int64(0), job.MissingLocalCount),
		max(int64(0), job.FailedCount),
		max(int64(0), job.BytesTotal),
		max(int64(0), job.BytesWritten),
		max(int64(0), job.BytesUploaded),
		job.CreatedAt,
		job.StartedAt,
		job.CompletedAt,
		job.UpdatedAt,
		job.Error,
		job.LeaseOwner,
		job.LeaseExpiresAt,
		payloadNull,
	)
	return err
}

// CreateGalleryJob inserts one gallery_jobs row and returns the stored job.
func (s *Store) CreateGalleryJob(ctx context.Context, job *GalleryJob, now time.Time) (*GalleryJob, error) {
	cp := *job
	cp.Payload = maps.Clone(job.Payload)
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		return insertGalleryJobOnConn(ctx, conn, &cp, now)
	}, db.WithMetricName("create_gallery_job"))
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

// GetGalleryJob returns one gallery_jobs row by kind and jobID, or (nil, nil) when missing.
func (s *Store) GetGalleryJob(ctx context.Context, kind, jobID string) (*GalleryJob, error) {
	var out *GalleryJob
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(
			ctx,
			`SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE kind = ? AND job_id = ?`,
			kind, jobID,
		)
		j, err := scanGalleryJob(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = j
		return nil
	}, db.WithMetricName("get_gallery_job"))
	return out, err
}

// GetGalleryJobsUpdatedAtEdges fetches {job_id: updated_at} for cross-worker SSE edge polling.
func (s *Store) GetGalleryJobsUpdatedAtEdges(ctx context.Context, kind string, jobIDs []string) (map[string]string, error) {
	edges := make(map[string]string, len(jobIDs))
	chunks := db.IterSQLiteInChunks(jobIDs, db.DefaultInClauseChunkSize)
	if len(chunks) == 0 {
		return edges, nil
	}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		for _, chunk := range chunks {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, 0, len(chunk)+1)
			args = append(args, kind)
			for _, id := range chunk {
				args = append(args, id)
			}
			rows, err := conn.QueryContext(
				ctx,
				`SELECT job_id, updated_at FROM gallery_jobs WHERE kind = ? AND job_id IN (`+placeholders+`)`,
				args...,
			)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id, updatedAt string
				if err := rows.Scan(&id, &updatedAt); err != nil {
					_ = rows.Close()
					return err
				}
				edges[id] = updatedAt
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()
		}
		return nil
	}, db.WithMetricName("get_gallery_jobs_updated_at_edges"))
	return edges, err
}

var (
	galleryJobAllowedUpdateCols = map[string]bool{
		"status": true, "stage": true, "message": true, "progress": true,
		"filename": true, "download_url": true, "path": true,
		"requested_count": true, "processed_count": true, "exported_count": true,
		"missing_count": true, "total_count": true, "compared_count": true,
		"uploaded_count": true, "pending_upload_count": true,
		"skipped_existing_count": true, "missing_local_count": true, "failed_count": true,
		"bytes_total": true, "bytes_written": true, "bytes_uploaded": true,
		"started_at": true, "completed_at": true, "updated_at": true,
		"error": true, "lease_owner": true, "lease_expires_at": true, "payload_json": true,
	}
	galleryJobIntUpdateCols = map[string]bool{
		"progress": true, "requested_count": true, "processed_count": true,
		"exported_count": true, "missing_count": true, "total_count": true,
		"compared_count": true, "uploaded_count": true, "pending_upload_count": true,
		"skipped_existing_count": true, "missing_local_count": true, "failed_count": true,
		"bytes_total": true, "bytes_written": true, "bytes_uploaded": true,
	}
)

func coerceNonNegInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return max(int64(0), int64(x))
	case int64:
		return max(int64(0), x)
	case float64:
		return max(int64(0), int64(x))
	default:
		return 0
	}
}

func normalizeGalleryJobUpdates(updates map[string]any, now time.Time) map[string]any {
	out := make(map[string]any, len(updates)+1)
	for k, v := range updates {
		col := k
		if col == "payload" {
			col = "payload_json"
		}
		if !galleryJobAllowedUpdateCols[col] {
			continue
		}
		if col == "payload_json" {
			switch p := v.(type) {
			case string:
				out[col] = p
			case map[string]any:
				if b, err := utils.MarshalNoEscapeHTML(p); err == nil {
					out[col] = string(b)
				}
			default:
				if p == nil {
					out[col] = "{}"
				}
			}
			continue
		}
		if galleryJobIntUpdateCols[col] {
			out[col] = coerceNonNegInt64(v)
		} else {
			switch sv := v.(type) {
			case nil:
				out[col] = nil
			case string:
				out[col] = sv
			case *string:
				if sv == nil {
					out[col] = nil
				} else {
					out[col] = *sv
				}
			default:
				out[col] = fmt.Sprint(v)
			}
		}
	}
	if _, ok := out["updated_at"]; !ok || out["updated_at"] == nil || out["updated_at"] == "" {
		out["updated_at"] = utils.UTCNow(now)
	}
	return out
}

// UpdateGalleryJob applies updates to jobID (optionally lease-fenced by leaseOwner) and returns the updated row.
func (s *Store) UpdateGalleryJob(
	ctx context.Context,
	jobID string,
	updates map[string]any,
	leaseOwner string,
	now time.Time,
	metricName string,
) (*GalleryJob, error) {
	if metricName == "" {
		metricName = "update_gallery_job"
	}
	if len(updates) == 0 {
		var out *GalleryJob
		err := s.db.Read(ctx, func(conn *sql.Conn) error {
			var row *sql.Row
			if leaseOwner != "" {
				row = conn.QueryRowContext(ctx, `SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE job_id = ? AND lease_owner = ?`, jobID, leaseOwner)
			} else {
				row = conn.QueryRowContext(ctx, `SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE job_id = ?`, jobID)
			}
			j, err := scanGalleryJob(row)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			out = j
			return nil
		}, db.WithMetricName(metricName))
		return out, err
	}

	normalized := normalizeGalleryJobUpdates(updates, now)
	keys := slices.Sorted(maps.Keys(normalized))
	setParts := make([]string, len(keys))
	vals := make([]any, len(keys))
	nowStr := utils.UTCNow(now)

	var out *GalleryJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if leaseOwner != "" {
			if rawPayload, ok := normalized["payload_json"].(string); ok {
				var curPayloadJSON sql.NullString
				_ = conn.QueryRowContext(
					ctx,
					`SELECT payload_json FROM gallery_jobs WHERE job_id = ? AND lease_owner = ?`,
					jobID, leaseOwner,
				).Scan(&curPayloadJSON)
				curPayload := decodeJSONDict(curPayloadJSON.String)
				if cr, _ := curPayload["cancel_requested"].(bool); cr {
					nextPayload := decodeJSONDict(rawPayload)
					nextPayload["cancel_requested"] = true
					if _, hasAt := nextPayload["cancel_requested_at"]; !hasAt {
						if at, ok := curPayload["cancel_requested_at"].(string); ok && at != "" {
							nextPayload["cancel_requested_at"] = at
						}
					}
					if b, err := utils.MarshalNoEscapeHTML(nextPayload); err == nil {
						normalized["payload_json"] = string(b)
					}
				}
			}
		}

		for i, k := range keys {
			setParts[i] = k + " = ?"
			vals[i] = normalized[k]
		}
		assignments := strings.Join(setParts, ", ")

		if leaseOwner != "" {
			args := append(append([]any(nil), vals...), jobID, leaseOwner, nowStr)
			res, err := conn.ExecContext(
				ctx,
				`UPDATE gallery_jobs SET `+assignments+`
				 WHERE job_id = ? AND lease_owner = ? AND status = 'running'
				   AND (lease_expires_at IS NULL OR lease_expires_at > ?)`,
				args...,
			)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n <= 0 {
				return nil
			}
		} else {
			args := append(append([]any(nil), vals...), jobID)
			if _, err := conn.ExecContext(
				ctx,
				`UPDATE gallery_jobs SET `+assignments+` WHERE job_id = ?`,
				args...,
			); err != nil {
				return err
			}
		}

		row := conn.QueryRowContext(ctx, `SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE job_id = ?`, jobID)
		j, err := scanGalleryJob(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = j
		return nil
	}, db.WithMetricName(metricName))
	return out, err
}

// UpdateGalleryJobProgress performs a write-only progress update without re-reading the row.
func (s *Store) UpdateGalleryJobProgress(
	ctx context.Context,
	jobID string,
	updates map[string]any,
	leaseOwner string,
	now time.Time,
) (bool, error) {
	normalized := normalizeGalleryJobUpdates(updates, now)
	if len(normalized) == 0 {
		return false, nil
	}
	keys := slices.Sorted(maps.Keys(normalized))
	setParts := make([]string, len(keys))
	vals := make([]any, len(keys))
	for i, k := range keys {
		setParts[i] = k + " = ?"
		vals[i] = normalized[k]
	}
	assignments := strings.Join(setParts, ", ")
	nowStr := utils.UTCNow(now)

	var updated bool
	err := s.db.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
		var res sql.Result
		var err error
		if leaseOwner != "" {
			args := append(append([]any(nil), vals...), jobID, leaseOwner, nowStr)
			res, err = conn.ExecContext(
				ctx,
				`UPDATE gallery_jobs SET `+assignments+`
				 WHERE job_id = ? AND lease_owner = ? AND status = 'running'
				   AND (lease_expires_at IS NULL OR lease_expires_at > ?)`,
				args...,
			)
		} else {
			args := append(append([]any(nil), vals...), jobID)
			res, err = conn.ExecContext(ctx, `UPDATE gallery_jobs SET `+assignments+` WHERE job_id = ?`, args...)
		}
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		updated = n > 0
		return nil
	})
	return updated, err
}

// ClaimGalleryJobIfUnstarted transitions one unstarted gallery job (status
// running, stage queued) with a single conditional UPDATE and returns the
// updated row. claimed is false when the job was missing or no longer in the
// unstarted state, so two concurrent claims of one slot let exactly one caller
// proceed (P1-7); the decision comes from RowsAffected, never a read-then-update.
func (s *Store) ClaimGalleryJobIfUnstarted(
	ctx context.Context,
	kind, jobID string,
	updates map[string]any,
	now time.Time,
) (claimed bool, job *GalleryJob, err error) {
	normalized := normalizeGalleryJobUpdates(updates, now)
	if len(normalized) == 0 {
		return false, nil, errors.New("claim updates are required")
	}
	keys := slices.Sorted(maps.Keys(normalized))
	setParts := make([]string, len(keys))
	vals := make([]any, len(keys))
	for i, k := range keys {
		setParts[i] = k + " = ?"
		vals[i] = normalized[k]
	}

	var out *GalleryJob
	err = s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		args := append(append([]any(nil), vals...), jobID, kind)
		res, err := conn.ExecContext(
			ctx,
			`UPDATE gallery_jobs SET `+strings.Join(setParts, ", ")+`
			 WHERE job_id = ? AND kind = ? AND status = 'running' AND stage = 'queued'`,
			args...,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n <= 0 {
			return nil
		}
		row := conn.QueryRowContext(ctx, `SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE job_id = ?`, jobID)
		j, err := scanGalleryJob(row)
		if err != nil {
			return err
		}
		out = j
		return nil
	}, db.WithMetricName("claim_gallery_job_if_unstarted"))
	if err != nil {
		return false, nil, err
	}
	return out != nil, out, nil
}

// RequestGalleryJobCancellation cancels a queued job immediately or requests cooperative cancellation for a running job.
func (s *Store) RequestGalleryJobCancellation(ctx context.Context, kind, jobID string, now time.Time) (*GalleryJob, error) {
	normKind := strings.TrimSpace(kind)
	normID := strings.TrimSpace(jobID)
	if normKind == "" || normID == "" {
		return nil, nil
	}
	nowStr := utils.UTCNow(now)
	var out *GalleryJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(
			ctx,
			`SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE kind = ? AND job_id = ?`,
			normKind, normID,
		)
		j, err := scanGalleryJob(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		payload := maps.Clone(j.Payload)
		if payload == nil {
			payload = map[string]any{}
		}
		switch j.Status {
		case "queued":
			ids := extractStringSlice(payload["ids"])
			var existingResults []map[string]any
			existingIDs := make(map[string]bool)
			if rawRes, ok := payload["results"].([]any); ok {
				for _, item := range rawRes {
					if m, ok := item.(map[string]any); ok {
						if imgID, _ := m["image_id"].(string); imgID != "" {
							existingResults = append(existingResults, m)
							existingIDs[imgID] = true
						}
					}
				}
			}
			results := append([]map[string]any(nil), existingResults...)
			for _, id := range ids {
				if existingIDs[id] {
					continue
				}
				results = append(results, map[string]any{
					"image_id": id,
					"filename": nil,
					"status":   "cancelled",
					"url":      nil,
					"markdown": nil,
					"error":    "Cancelled before upload",
				})
			}
			payload["results"] = results
			reqCount := max(j.RequestedCount, int64(len(ids)))
			var uploadedCount, failedCount int64
			for _, r := range results {
				switch r["status"] {
				case "ok":
					uploadedCount++
				case "error":
					failedCount++
				}
			}
			pBytes, _ := utils.MarshalNoEscapeHTML(payload)
			if _, err := conn.ExecContext(
				ctx,
				`UPDATE gallery_jobs
				 SET status = 'cancelled', stage = 'cancelled', message = 'NodeImage upload cancelled',
				     progress = 100, requested_count = ?, processed_count = ?, uploaded_count = ?, failed_count = ?,
				     completed_at = ?, updated_at = ?, error = NULL, lease_owner = NULL, lease_expires_at = NULL,
				     payload_json = ?
				 WHERE kind = ? AND job_id = ? AND status = 'queued'`,
				reqCount, reqCount, uploadedCount, failedCount, nowStr, nowStr, string(pBytes), normKind, normID,
			); err != nil {
				return err
			}
		case "running":
			payload["cancel_requested"] = true
			payload["cancel_requested_at"] = nowStr
			pBytes, _ := utils.MarshalNoEscapeHTML(payload)
			if _, err := conn.ExecContext(
				ctx,
				`UPDATE gallery_jobs
				 SET stage = 'cancelling', message = 'Cancelling NodeImage upload',
				     updated_at = ?, payload_json = ?
				 WHERE kind = ? AND job_id = ? AND status = 'running'`,
				nowStr, string(pBytes), normKind, normID,
			); err != nil {
				return err
			}
		}

		updatedRow := conn.QueryRowContext(
			ctx,
			`SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE kind = ? AND job_id = ?`,
			normKind, normID,
		)
		updatedJob, err := scanGalleryJob(updatedRow)
		if err != nil {
			return err
		}
		out = updatedJob
		return nil
	}, db.WithMetricName("request_gallery_job_cancellation"))
	return out, err
}

func extractStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		if sArr, ok := v.([]string); ok {
			return slices.Clone(sArr)
		}
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// RenewGalleryJobLease extends lease_expires_at if the running job is still owned by leaseOwner.
func (s *Store) RenewGalleryJobLease(ctx context.Context, jobID, leaseOwner string, leaseExpiresAt, now time.Time) (bool, error) {
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	var renewed bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE gallery_jobs
			 SET lease_expires_at = ?, updated_at = ?
			 WHERE job_id = ? AND status = 'running' AND lease_owner = ?
			   AND (lease_expires_at IS NULL OR lease_expires_at > ?)`,
			expStr, nowStr, jobID, leaseOwner, nowStr,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		renewed = n > 0
		return nil
	}, db.WithMetricName("renew_gallery_job_lease"))
	return renewed, err
}

// CountActiveGalleryJobs counts queued or unexpired-running jobs for kind.
func (s *Store) CountActiveGalleryJobs(ctx context.Context, kind string, now time.Time) (int, error) {
	nowStr := utils.UTCNow(now)
	var count int
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM gallery_jobs
			 WHERE kind = ? AND (status = 'queued' OR (status = 'running' AND (lease_expires_at IS NULL OR lease_expires_at > ?)))`,
			kind, nowStr,
		).Scan(&count)
	}, db.WithMetricName("count_active_gallery_jobs"))
	return count, err
}

// ReserveGalleryJobCapacity atomically inserts job iff active count across countedKinds < maxActive.
func (s *Store) ReserveGalleryJobCapacity(
	ctx context.Context,
	job *GalleryJob,
	countedKinds []string,
	maxActive int,
	now time.Time,
) (*GalleryJob, error) {
	kinds := db.UniqueSQLiteValues(append(slices.Clone(countedKinds), job.Kind))
	placeholders := strings.Repeat("?,", len(kinds)-1) + "?"
	nowStr := utils.UTCNow(now)
	limit := max(1, maxActive)

	cp := *job
	cp.Payload = maps.Clone(job.Payload)
	var reserved *GalleryJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		args := make([]any, 0, len(kinds)+1)
		for _, k := range kinds {
			args = append(args, k)
		}
		args = append(args, nowStr)
		var active int
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM gallery_jobs
			 WHERE kind IN (`+placeholders+`)
			   AND (status = 'queued' OR (status = 'running' AND (lease_expires_at IS NULL OR lease_expires_at > ?)))`,
			args...,
		).Scan(&active); err != nil {
			return err
		}
		if active >= limit {
			return nil
		}
		if err := insertGalleryJobOnConn(ctx, conn, &cp, now); err != nil {
			return err
		}
		reserved = &cp
		return nil
	}, db.WithMetricName("reserve_gallery_job_capacity"))
	return reserved, err
}

// HasClaimableGalleryJob returns true if a queued or lease-expired running job exists for kind.
func (s *Store) HasClaimableGalleryJob(ctx context.Context, kind string, now time.Time) (bool, error) {
	nowStr := utils.UTCNow(now)
	var has bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var one int
		err := conn.QueryRowContext(
			ctx,
			`SELECT 1 FROM gallery_jobs
			 WHERE kind = ? AND (status = 'queued' OR (status = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?))
			 LIMIT 1`,
			kind, nowStr,
		).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		has = true
		return nil
	}, db.WithMetricName("has_claimable_gallery_job"))
	return has, err
}

// ClaimNextGalleryJob claims the oldest queued or expired-lease running job for kind under runningLimit.
func (s *Store) ClaimNextGalleryJob(
	ctx context.Context,
	kind, workerID string,
	leaseExpiresAt, now time.Time,
	runningLimit int,
	countedKinds []string,
) (*GalleryJob, error) {
	activeKinds := db.UniqueSQLiteValues(append(slices.Clone(countedKinds), kind))
	placeholders := strings.Repeat("?,", len(activeKinds)-1) + "?"
	limit := max(1, runningLimit)
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)

	var claimed *GalleryJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		args := make([]any, 0, len(activeKinds)+1)
		for _, k := range activeKinds {
			args = append(args, k)
		}
		args = append(args, nowStr)
		var runningCount int
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM gallery_jobs
			 WHERE kind IN (`+placeholders+`) AND status = 'running'
			   AND (lease_expires_at IS NULL OR lease_expires_at > ?)`,
			args...,
		).Scan(&runningCount); err != nil {
			return err
		}
		if runningCount >= limit {
			return nil
		}

		var candidateID string
		var candidateStarted sql.NullString
		err := conn.QueryRowContext(
			ctx,
			`SELECT job_id, started_at FROM gallery_jobs
			 WHERE kind = ?
			   AND (status = 'queued' OR (status = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?))
			 ORDER BY CASE WHEN status = 'running' THEN 0 ELSE 1 END, created_at ASC
			 LIMIT 1`,
			kind, nowStr,
		).Scan(&candidateID, &candidateStarted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		startedAt := nowStr
		if candidateStarted.Valid && candidateStarted.String != "" {
			startedAt = candidateStarted.String
		}
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE gallery_jobs
			 SET status = 'running', lease_owner = ?, lease_expires_at = ?, started_at = ?, updated_at = ?
			 WHERE job_id = ?`,
			workerID, expStr, startedAt, nowStr, candidateID,
		); err != nil {
			return err
		}
		row := conn.QueryRowContext(ctx, `SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE job_id = ?`, candidateID)
		j, err := scanGalleryJob(row)
		if err != nil {
			return err
		}
		claimed = j
		return nil
	}, db.WithMetricName("claim_next_gallery_job"))
	return claimed, err
}

// deleteGalleryJobsByIDOnConn deletes the given jobs in set operations, one
// statement per chunk, instead of one DELETE round-trip per row.
func deleteGalleryJobsByIDOnConn(ctx context.Context, conn *sql.Conn, jobs []*GalleryJob) error {
	if len(jobs) == 0 {
		return nil
	}
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.JobID
	}
	for _, chunk := range db.IterSQLiteInChunks(ids, db.DefaultInClauseChunkSize) {
		ph := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM gallery_jobs WHERE job_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// CleanupExpiredGalleryJobs removes lease-expired running jobs for kind and returns deleted rows.
func (s *Store) CleanupExpiredGalleryJobs(ctx context.Context, kind string, now time.Time) ([]*GalleryJob, error) {
	nowStr := utils.UTCNow(now)
	var removed []*GalleryJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		removed = removed[:0]
		rows, err := conn.QueryContext(
			ctx,
			`SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs
			 WHERE kind = ? AND status = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?`,
			kind, nowStr,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			j, err := scanGalleryJob(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			removed = append(removed, j)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if err := deleteGalleryJobsByIDOnConn(ctx, conn, removed); err != nil {
			return err
		}
		return nil
	}, db.WithMetricName("cleanup_expired_gallery_jobs"))
	return removed, err
}

// CleanupStaleGalleryJobs removes terminal jobs older than ttlSeconds and returns deleted rows.
func (s *Store) CleanupStaleGalleryJobs(
	ctx context.Context,
	kind string,
	ttlSeconds int,
	terminalStatuses []string,
	now time.Time,
) ([]*GalleryJob, error) {
	if len(terminalStatuses) == 0 {
		terminalStatuses = []string{"success", "error"}
	}
	statuses := db.UniqueSQLiteValues(terminalStatuses)
	if len(statuses) == 0 {
		return nil, nil
	}
	cutoff := utils.UTCNow(now.Add(-time.Duration(max(0, ttlSeconds)) * time.Second))
	placeholders := strings.Repeat("?,", len(statuses)-1) + "?"

	var removed []*GalleryJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		removed = removed[:0]
		args := make([]any, 0, len(statuses)+2)
		args = append(args, kind)
		for _, st := range statuses {
			args = append(args, st)
		}
		args = append(args, cutoff)
		rows, err := conn.QueryContext(
			ctx,
			`SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs
			 WHERE kind = ? AND status IN (`+placeholders+`) AND updated_at <= ?`,
			args...,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			j, err := scanGalleryJob(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			removed = append(removed, j)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if err := deleteGalleryJobsByIDOnConn(ctx, conn, removed); err != nil {
			return err
		}
		return nil
	}, db.WithMetricName("cleanup_stale_gallery_jobs"))
	return removed, err
}

// DeleteGalleryJob deletes and returns one job by kind and jobID.
func (s *Store) DeleteGalleryJob(ctx context.Context, kind, jobID string) (*GalleryJob, error) {
	var deleted *GalleryJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(
			ctx,
			`SELECT `+galleryJobColumnsSQL+` FROM gallery_jobs WHERE kind = ? AND job_id = ?`,
			kind, jobID,
		)
		j, err := scanGalleryJob(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM gallery_jobs WHERE job_id = ?`, jobID); err != nil {
			return err
		}
		deleted = j
		return nil
	}, db.WithMetricName("delete_gallery_job"))
	return deleted, err
}

// ListGalleryJobIDsWithFiles returns job IDs with non-null path for kind.
func (s *Store) ListGalleryJobIDsWithFiles(ctx context.Context, kind string) (map[string]bool, error) {
	out := make(map[string]bool)
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `SELECT job_id FROM gallery_jobs WHERE kind = ? AND path IS NOT NULL`, kind)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out[id] = true
		}
		return rows.Err()
	}, db.WithMetricName("list_gallery_job_ids_with_files"))
	return out, err
}

// ReserveImportUploadCapacity enforces global temp-byte reservation and per-IP rate limits in SQLite.
func (s *Store) ReserveImportUploadCapacity(
	ctx context.Context,
	reservationID, clientIP string,
	byteCount, maxTotalBytes int64,
	perIPLimit int,
	leaseExpiresAt, now time.Time,
) (bool, string, error) {
	normID := strings.TrimSpace(reservationID)
	if normID == "" || byteCount <= 0 {
		return false, "invalid", nil
	}
	normIP := strings.TrimSpace(clientIP)
	if normIP == "" {
		normIP = "unknown"
	}
	if len(normIP) > 256 {
		normIP = normIP[:256]
	}
	totalLimit := max(int64(1), maxTotalBytes)
	ipLimit := max(1, perIPLimit)
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	windowStart := utils.UTCNow(now.Add(-60 * time.Second))

	var reserved bool
	var reason string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM import_upload_reservations WHERE lease_expires_at <= ?`, nowStr); err != nil {
			return err
		}
		var currentBytes int64
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COALESCE(SUM(byte_count), 0) FROM import_upload_reservations WHERE lease_expires_at > ?`,
			nowStr,
		).Scan(&currentBytes); err != nil {
			return err
		}
		if currentBytes+byteCount > totalLimit {
			reserved = false
			reason = "temp_space"
			return nil
		}

		var ipCount int
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM import_upload_reservations WHERE client_ip = ? AND created_at > ?`,
			normIP, windowStart,
		).Scan(&ipCount); err != nil {
			return err
		}
		if ipCount >= ipLimit {
			reserved = false
			reason = "ip_rate"
			return nil
		}

		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO import_upload_reservations (reservation_id, client_ip, byte_count, created_at, updated_at, lease_expires_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			normID, normIP, byteCount, nowStr, nowStr, expStr,
		); err != nil {
			return err
		}
		reserved = true
		reason = "reserved"
		return nil
	}, db.WithMetricName("reserve_import_upload_capacity"))
	return reserved, reason, err
}

// ResizeImportUploadReservation shrinks/updates an active reservation to actual uploaded byte count.
func (s *Store) ResizeImportUploadReservation(ctx context.Context, reservationID string, byteCount int64, now time.Time) (bool, error) {
	normID := strings.TrimSpace(reservationID)
	if normID == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM import_upload_reservations WHERE lease_expires_at <= ?`, nowStr); err != nil {
			return err
		}
		res, err := conn.ExecContext(
			ctx,
			`UPDATE import_upload_reservations SET byte_count = ?, updated_at = ? WHERE reservation_id = ? AND lease_expires_at > ?`,
			max(int64(0), byteCount), nowStr, normID, nowStr,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	}, db.WithMetricName("resize_import_upload_reservation"))
	return ok, err
}

// ReleaseImportUploadReservation deletes an import upload reservation.
func (s *Store) ReleaseImportUploadReservation(ctx context.Context, reservationID string, now time.Time) (bool, error) {
	normID := strings.TrimSpace(reservationID)
	if normID == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM import_upload_reservations WHERE lease_expires_at <= ?`, nowStr); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `DELETE FROM import_upload_reservations WHERE reservation_id = ?`, normID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	}, db.WithMetricName("release_import_upload_reservation"))
	return ok, err
}
