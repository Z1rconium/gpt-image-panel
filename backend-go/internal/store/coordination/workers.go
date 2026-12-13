package coordination

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const workerMetricSnapshotTTLSeconds = 300

// ImageQueueRuntimeMetrics holds live unit and edit-source reservation counts from SQLite.
type ImageQueueRuntimeMetrics struct {
	Running                int64
	Queued                 int64
	PendingEditSourceBytes int64
}

// RuntimeCoordinationMetrics holds shared SQLite coordination gauges, active leases, and worker snapshots.
type RuntimeCoordinationMetrics struct {
	Gauges           map[string]float64
	BackgroundLeases []observability.BackgroundLease
	Workers          []observability.WorkerSnapshot
}

// GetImageQueueRuntimeMetrics reads queue counts and edit-source reservations on one read connection.
func (s *Store) GetImageQueueRuntimeMetrics(ctx context.Context) (ImageQueueRuntimeMetrics, error) {
	var out ImageQueueRuntimeMetrics
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		err := conn.QueryRowContext(
			ctx,
			`SELECT
			   COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0) AS running_count,
			   COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END), 0) AS queued_count
			 FROM image_job_units
			 WHERE status IN ('queued', 'running')`,
		).Scan(&out.Running, &out.Queued)
		if err != nil {
			return err
		}
		return conn.QueryRowContext(
			ctx,
			`SELECT COALESCE(SUM(byte_count), 0) FROM edit_source_reservations`,
		).Scan(&out.PendingEditSourceBytes)
	}, db.WithMetricName("snapshot_image_queue"))
	return out, err
}

func readRuntimeCoordinationOnConn(ctx context.Context, conn *sql.Conn, now time.Time) (RuntimeCoordinationMetrics, error) {
	nowUTC := now.UTC()
	nowStr := utils.UTCNow(nowUTC)

	var activeSSESlots int
	if err := conn.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sse_slots WHERE lease_expires_at > ?`,
		nowStr,
	).Scan(&activeSSESlots); err != nil {
		return RuntimeCoordinationMetrics{}, err
	}

	hbRows, err := conn.QueryContext(ctx, `SELECT worker_id, last_seen_at, active_units FROM worker_heartbeats`)
	if err != nil {
		return RuntimeCoordinationMetrics{}, err
	}
	var maxHBAge float64
	hasHBAge := false
	activeWorkers := 0
	activeUnits := 0
	for hbRows.Next() {
		var workerID string
		var lastSeen string
		var units sql.NullInt64
		if err := hbRows.Scan(&workerID, &lastSeen, &units); err != nil {
			_ = hbRows.Close()
			return RuntimeCoordinationMetrics{}, err
		}
		seenAt, ok := db.CoerceISODatetime(lastSeen)
		if !ok {
			continue
		}
		age := math.Max(0, nowUTC.Sub(seenAt).Seconds())
		if !hasHBAge || age > maxHBAge {
			maxHBAge = age
			hasHBAge = true
		}
		if age <= workerMetricSnapshotTTLSeconds {
			activeWorkers++
			if units.Valid && units.Int64 > 0 {
				activeUnits += int(units.Int64)
			}
		}
	}
	if err := hbRows.Err(); err != nil {
		_ = hbRows.Close()
		return RuntimeCoordinationMetrics{}, err
	}
	_ = hbRows.Close()

	leaseRows, err := conn.QueryContext(
		ctx,
		`SELECT name, owner, lease_expires_at, updated_at, completed_at
		 FROM background_leases
		 ORDER BY name`,
	)
	if err != nil {
		return RuntimeCoordinationMetrics{}, err
	}
	activeLeases := []observability.BackgroundLease{}
	for leaseRows.Next() {
		var name, owner, expiresAt, updatedAt string
		var completedAt sql.NullString
		if err := leaseRows.Scan(&name, &owner, &expiresAt, &updatedAt, &completedAt); err != nil {
			_ = leaseRows.Close()
			return RuntimeCoordinationMetrics{}, err
		}
		if expiresAt <= nowStr {
			continue
		}
		var compPtr *string
		if completedAt.Valid && completedAt.String != "" {
			v := completedAt.String
			compPtr = &v
		}
		activeLeases = append(activeLeases, observability.BackgroundLease{
			Name:           name,
			Owner:          owner,
			LeaseExpiresAt: expiresAt,
			UpdatedAt:      updatedAt,
			CompletedAt:    compPtr,
		})
	}
	if err := leaseRows.Err(); err != nil {
		_ = leaseRows.Close()
		return RuntimeCoordinationMetrics{}, err
	}
	_ = leaseRows.Close()

	cutoff := utils.UTCNow(nowUTC.Add(-time.Duration(workerMetricSnapshotTTLSeconds) * time.Second))
	snapRows, err := conn.QueryContext(
		ctx,
		`SELECT worker_id, snapshot_json, updated_at
		 FROM worker_metric_snapshots
		 WHERE updated_at > ?
		 ORDER BY updated_at DESC`,
		cutoff,
	)
	if err != nil {
		return RuntimeCoordinationMetrics{}, err
	}
	workers := []observability.WorkerSnapshot{}
	for snapRows.Next() {
		var workerID, snapJSON, updatedAt string
		if err := snapRows.Scan(&workerID, &snapJSON, &updatedAt); err != nil {
			_ = snapRows.Close()
			return RuntimeCoordinationMetrics{}, err
		}
		var payload observability.WorkerMetricsPayload
		if err := json.Unmarshal([]byte(snapJSON), &payload); err != nil {
			payload = observability.WorkerMetricsPayload{}
		}
		if payload.Counters == nil {
			payload.Counters = map[string]int64{}
		}
		if payload.Gauges == nil {
			payload.Gauges = map[string]float64{}
		}
		if payload.Rates == nil {
			payload.Rates = map[string]float64{}
		}
		if payload.TimingsMs == nil {
			payload.TimingsMs = map[string]observability.TimingSummary{}
		}
		var agePtr *float64
		if updatedAtDT, ok := db.CoerceISODatetime(updatedAt); ok {
			age := math.Round(math.Max(0, nowUTC.Sub(updatedAtDT).Seconds())*1000) / 1000
			agePtr = &age
		}
		workers = append(workers, observability.WorkerSnapshot{
			WorkerID:   workerID,
			UpdatedAt:  updatedAt,
			AgeSeconds: agePtr,
			Snapshot:   payload,
		})
	}
	if err := snapRows.Err(); err != nil {
		_ = snapRows.Close()
		return RuntimeCoordinationMetrics{}, err
	}
	_ = snapRows.Close()

	return RuntimeCoordinationMetrics{
		Gauges: map[string]float64{
			"sse.active_connections":            float64(activeSSESlots),
			"sse.expired_slots_cleaned":         0,
			"workers.active":                    float64(activeWorkers),
			"workers.heartbeat_age_max_seconds": math.Round(maxHBAge*1000) / 1000,
			"workers.active_units":              float64(activeUnits),
			"background_leases.active":          float64(len(activeLeases)),
		},
		BackgroundLeases: activeLeases,
		Workers:          workers,
	}, nil
}

// GetRuntimeCoordinationMetrics reads shared coordination state from SQLite.
func (s *Store) GetRuntimeCoordinationMetrics(ctx context.Context, now time.Time) (RuntimeCoordinationMetrics, error) {
	var out RuntimeCoordinationMetrics
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var err error
		out, err = readRuntimeCoordinationOnConn(ctx, conn, now)
		return err
	}, db.WithMetricName("get_runtime_coordination_metrics"))
	return out, err
}

// RefreshRuntimeCoordinationMetrics cleans expired SSE slots, publishes worker_metric_snapshots,
// and returns the refreshed coordination metrics.
func (s *Store) RefreshRuntimeCoordinationMetrics(
	ctx context.Context,
	workerID string,
	payload observability.WorkerMetricsPayload,
	now time.Time,
) (RuntimeCoordinationMetrics, error) {
	nowUTC := now.UTC()
	nowStr := utils.UTCNow(nowUTC)
	encoded, err := utils.MarshalNoEscapeHTML(payload)
	if err != nil {
		return RuntimeCoordinationMetrics{}, err
	}

	var expiredCleaned int64
	if err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM sse_slots WHERE lease_expires_at <= ?`, nowStr)
		if err != nil {
			return err
		}
		expiredCleaned, _ = res.RowsAffected()

		if workerID != "" {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO worker_metric_snapshots (worker_id, snapshot_json, updated_at)
				 VALUES (?, ?, ?)
				 ON CONFLICT(worker_id) DO UPDATE SET
				   snapshot_json = excluded.snapshot_json,
				   updated_at = excluded.updated_at`,
				workerID, string(encoded), nowStr,
			); err != nil {
				return err
			}
		}
		return nil
	}, db.WithMetricName("refresh_runtime_coordination_metrics"), db.WithNoRetry()); err != nil {
		return RuntimeCoordinationMetrics{}, err
	}

	out, err := s.GetRuntimeCoordinationMetrics(ctx, nowUTC)
	if err != nil {
		return RuntimeCoordinationMetrics{}, err
	}
	if out.Gauges == nil {
		out.Gauges = map[string]float64{}
	}
	out.Gauges["sse.expired_slots_cleaned"] = float64(expiredCleaned)
	return out, nil
}

// TouchWorkerHeartbeat upserts a row in worker_heartbeats for workerID.
func (s *Store) TouchWorkerHeartbeat(ctx context.Context, workerID string, activeUnits int, now time.Time) error {
	if workerID == "" {
		return nil
	}
	nowStr := utils.UTCNow(now.UTC())
	return s.db.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO worker_heartbeats (worker_id, last_seen_at, active_units)
			 VALUES (?, ?, ?)
			 ON CONFLICT(worker_id) DO UPDATE SET
			   last_seen_at = excluded.last_seen_at,
			   active_units = excluded.active_units`,
			workerID, nowStr, max(0, activeUnits),
		)
		return err
	})
}

// TouchWorkerHeartbeatLiveness updates only last_seen_at, preserving the
// active-units count (A3: the ~15s pure-liveness loop used to overwrite the
// dispatcher's ~5s real active count with 0 on every tick). The insert keeps
// active_units=0 so a first-ever heartbeat still creates a usable row.
func (s *Store) TouchWorkerHeartbeatLiveness(ctx context.Context, workerID string, now time.Time) error {
	if workerID == "" {
		return nil
	}
	nowStr := utils.UTCNow(now.UTC())
	return s.db.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO worker_heartbeats (worker_id, last_seen_at, active_units)
			 VALUES (?, ?, 0)
			 ON CONFLICT(worker_id) DO UPDATE SET
			   last_seen_at = excluded.last_seen_at`,
			workerID, nowStr,
		)
		return err
	})
}

// CountOtherActiveWorkers counts active worker heartbeat rows belonging to other worker IDs within window.
func (s *Store) CountOtherActiveWorkers(ctx context.Context, selfWorkerID string, window time.Duration, now time.Time) (int, error) {
	cutoff := utils.UTCNow(now.UTC().Add(-window))
	var count int
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM worker_heartbeats WHERE worker_id != ? AND last_seen_at > ?`,
			selfWorkerID, cutoff,
		).Scan(&count)
	}, db.WithMetricName("count_other_active_workers"))
	return count, err
}

// DeleteWorkerHeartbeat removes workerID's heartbeat row on graceful shutdown.
func (s *Store) DeleteWorkerHeartbeat(ctx context.Context, workerID string) error {
	if workerID == "" {
		return nil
	}
	return s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DELETE FROM worker_heartbeats WHERE worker_id = ?`, workerID)
		return err
	}, db.WithMetricName("delete_worker_heartbeat"), db.WithNoRetry())
}

// CleanupAuxiliaryState prunes orphan thumbnail_jobs, orphan r2_sync_state, and stale worker rows.
func (s *Store) CleanupAuxiliaryState(ctx context.Context, now time.Time) (map[string]int64, error) {
	cutoff := utils.UTCNow(now.UTC().Add(-time.Duration(workerMetricSnapshotTTLSeconds) * time.Second))
	counts := map[string]int64{
		"thumbnail_jobs":          0,
		"r2_sync_state":           0,
		"worker_heartbeats":       0,
		"worker_metric_snapshots": 0,
	}
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		queries := []struct {
			key string
			sql string
			arg []any
		}{
			{
				"thumbnail_jobs",
				`DELETE FROM thumbnail_jobs WHERE NOT EXISTS (SELECT 1 FROM gallery_entries WHERE gallery_entries.filename = thumbnail_jobs.filename)`,
				nil,
			},
			{
				"r2_sync_state",
				`DELETE FROM r2_sync_state WHERE NOT EXISTS (SELECT 1 FROM gallery_entries WHERE gallery_entries.filename = r2_sync_state.filename)`,
				nil,
			},
			{
				"worker_heartbeats",
				`DELETE FROM worker_heartbeats WHERE last_seen_at <= ?`,
				[]any{cutoff},
			},
			{
				"worker_metric_snapshots",
				`DELETE FROM worker_metric_snapshots WHERE updated_at <= ?`,
				[]any{cutoff},
			},
		}
		for _, q := range queries {
			res, err := conn.ExecContext(ctx, q.sql, q.arg...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			counts[q.key] = max(int64(0), n)
		}
		return nil
	}, db.WithMetricName("cleanup_auxiliary_state"))
	return counts, err
}
