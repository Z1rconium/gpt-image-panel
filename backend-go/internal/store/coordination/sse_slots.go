package coordination

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// SSESlotRefreshResult reports the outcome of a best-effort SSE slot refresh.
type SSESlotRefreshResult int

const (
	// SSESlotRefreshed means the lease was extended.
	SSESlotRefreshed SSESlotRefreshResult = iota
	// SSESlotMissing means the slot row is gone or already expired: the connection should stop.
	SSESlotMissing
	// SSESlotRefreshBusy means the global write lock was held: retry on the next heartbeat.
	SSESlotRefreshBusy
)

// AcquireSSESlot enforces global and per-IP SSE slot quotas in SQLite.
// Expired rows are reaped by RefreshRuntimeCoordinationMetrics; quota counts
// filter on lease_expires_at so stale rows never block new connections.
func (s *Store) AcquireSSESlot(
	ctx context.Context,
	clientIP, connectionID string,
	leaseExpiresAt, now time.Time,
	maxGlobal, maxPerIP int,
) (bool, string, error) {
	normIP := strings.TrimSpace(clientIP)
	if normIP == "" {
		normIP = "unknown"
	}
	if len(normIP) > 256 {
		normIP = normIP[:256]
	}
	normConn := strings.TrimSpace(connectionID)
	if normConn == "" {
		return false, "invalid_connection", nil
	}
	globalLimit := max(1, maxGlobal)
	ipLimit := max(1, maxPerIP)
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)

	var acquired bool
	var reason string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var globalCount int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots WHERE lease_expires_at > ?`, nowStr).Scan(&globalCount); err != nil {
			return err
		}
		if globalCount >= globalLimit {
			acquired = false
			reason = "global_limit"
			return nil
		}

		var perIPCount int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots WHERE client_ip = ? AND lease_expires_at > ?`, normIP, nowStr).Scan(&perIPCount); err != nil {
			return err
		}
		if perIPCount >= ipLimit {
			acquired = false
			reason = "per_ip_limit"
			return nil
		}

		// connection_id is the primary key: an expired remnant of the same
		// connection may still exist until the periodic reaper runs, so
		// upsert over it instead of failing on the conflict.
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO sse_slots (connection_id, client_ip, acquired_at, lease_expires_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(connection_id) DO UPDATE SET
			   client_ip = excluded.client_ip,
			   acquired_at = excluded.acquired_at,
			   lease_expires_at = excluded.lease_expires_at`,
			normConn, normIP, nowStr, expStr,
		); err != nil {
			return err
		}
		acquired = true
		reason = "acquired"
		return nil
	}, db.WithMetricName("acquire_sse_slot"))
	return acquired, reason, err
}

// RefreshSSESlot extends the lease on an active SSE connection row.
// It is best-effort: when the global write lock is busy the refresh is
// deferred (SSESlotRefreshBusy) and the caller retries on its next heartbeat.
func (s *Store) RefreshSSESlot(ctx context.Context, connectionID string, leaseExpiresAt, now time.Time) (SSESlotRefreshResult, error) {
	normConn := strings.TrimSpace(connectionID)
	if normConn == "" {
		return SSESlotMissing, nil
	}
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	result := SSESlotRefreshBusy
	err := s.db.BestEffortWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE sse_slots SET lease_expires_at = ? WHERE connection_id = ? AND lease_expires_at > ?`,
			expStr, normConn, nowStr,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			result = SSESlotRefreshed
		} else {
			result = SSESlotMissing
		}
		return nil
	})
	return result, err
}

// ReleaseSSESlot deletes the SSE connection lease row.
func (s *Store) ReleaseSSESlot(ctx context.Context, connectionID string, now time.Time) (bool, error) {
	normConn := strings.TrimSpace(connectionID)
	if normConn == "" {
		return false, nil
	}
	var released bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM sse_slots WHERE connection_id = ?`, normConn)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		released = n > 0
		return nil
	}, db.WithMetricName("release_sse_slot"))
	return released, err
}

// CountActiveSSESlots counts active unexpired SSE slots globally or for one clientIP.
func (s *Store) CountActiveSSESlots(ctx context.Context, clientIP string, now time.Time) (int, error) {
	nowStr := utils.UTCNow(now)
	var count int
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		if clientIP == "" {
			return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots WHERE lease_expires_at > ?`, nowStr).Scan(&count)
		}
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots WHERE client_ip = ? AND lease_expires_at > ?`, clientIP, nowStr).Scan(&count)
	})
	return count, err
}
