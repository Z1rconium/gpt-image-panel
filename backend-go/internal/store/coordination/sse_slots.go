package coordination

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func cleanupExpiredSSESlotsOnConn(ctx context.Context, conn *sql.Conn, nowStr string) (int64, error) {
	res, err := conn.ExecContext(ctx, `DELETE FROM sse_slots WHERE lease_expires_at <= ?`, nowStr)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// AcquireSSESlot enforces global and per-IP SSE slot quotas in SQLite.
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
		if _, err := cleanupExpiredSSESlotsOnConn(ctx, conn, nowStr); err != nil {
			return err
		}
		var globalCount int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots`).Scan(&globalCount); err != nil {
			return err
		}
		if globalCount >= globalLimit {
			acquired = false
			reason = "global_limit"
			return nil
		}

		var perIPCount int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots WHERE client_ip = ?`, normIP).Scan(&perIPCount); err != nil {
			return err
		}
		if perIPCount >= ipLimit {
			acquired = false
			reason = "per_ip_limit"
			return nil
		}

		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO sse_slots (connection_id, client_ip, acquired_at, lease_expires_at) VALUES (?, ?, ?, ?)`,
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
func (s *Store) RefreshSSESlot(ctx context.Context, connectionID string, leaseExpiresAt, now time.Time) (bool, error) {
	normConn := strings.TrimSpace(connectionID)
	if normConn == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	var refreshed bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := cleanupExpiredSSESlotsOnConn(ctx, conn, nowStr); err != nil {
			return err
		}
		res, err := conn.ExecContext(
			ctx,
			`UPDATE sse_slots SET lease_expires_at = ? WHERE connection_id = ?`,
			expStr, normConn,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		refreshed = n > 0
		return nil
	}, db.WithMetricName("refresh_sse_slot"))
	return refreshed, err
}

// ReleaseSSESlot deletes the SSE connection lease row.
func (s *Store) ReleaseSSESlot(ctx context.Context, connectionID string, now time.Time) (bool, error) {
	normConn := strings.TrimSpace(connectionID)
	if normConn == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	var released bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := cleanupExpiredSSESlotsOnConn(ctx, conn, nowStr); err != nil {
			return err
		}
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
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := cleanupExpiredSSESlotsOnConn(ctx, conn, nowStr); err != nil {
			return err
		}
		if clientIP == "" {
			return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots WHERE lease_expires_at > ?`, nowStr).Scan(&count)
		}
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sse_slots WHERE client_ip = ? AND lease_expires_at > ?`, clientIP, nowStr).Scan(&count)
	}, db.WithMetricName("count_active_sse_slots"))
	return count, err
}
