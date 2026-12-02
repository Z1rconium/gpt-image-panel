package coordination

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// Store provides SQLite coordination operations shared across Python and Go workers.
type Store struct {
	db *db.DB
}

// NewStore creates a coordination Store backed by database.
func NewStore(database *db.DB) *Store {
	return &Store{db: database}
}

// NormalizeAccessClientIP normalizes client_ip identically to Python ipaddress.ip_address(...).compressed.
func NormalizeAccessClientIP(clientIP string) string {
	trimmed := strings.TrimSpace(clientIP)
	if len(trimmed) > 256 {
		trimmed = trimmed[:256]
	}
	if trimmed == "" {
		trimmed = "unknown"
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return addr.String()
	}
	return trimmed
}

// GetAccessLockout returns remaining lockout seconds for clientIP, or 0 when allowed (read-only, no write txn).
func (s *Store) GetAccessLockout(ctx context.Context, clientIP string, maxFailures, lockoutSeconds int, now time.Time) (int, error) {
	maxCount := max(1, maxFailures)
	lockout := max(1, lockoutSeconds)
	normalizedIP := NormalizeAccessClientIP(clientIP)
	currentTime := float64(now.UnixNano()) / 1e9

	var remaining int
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var failureCount int
		var lastFailedAt float64
		err := conn.QueryRowContext(
			ctx,
			`SELECT failure_count, last_failed_at FROM access_failures WHERE client_ip = ?`,
			normalizedIP,
		).Scan(&failureCount, &lastFailedAt)
		if errors.Is(err, sql.ErrNoRows) {
			remaining = 0
			return nil
		}
		if err != nil {
			return err
		}
		elapsed := currentTime - lastFailedAt
		if elapsed < float64(lockout) && failureCount >= maxCount {
			rem := int(float64(lockout) - elapsed)
			if rem < 1 {
				rem = 1
			}
			remaining = rem
		}
		return nil
	}, db.WithMetricName("get_access_lockout"))
	return remaining, err
}

// RecordAccessFailure records a failed access attempt, cleans expired rows, and trims overflow.
func (s *Store) RecordAccessFailure(ctx context.Context, clientIP string, lockoutSeconds, maxEntries int, now time.Time) (int, error) {
	lockout := max(1, lockoutSeconds)
	maxSize := max(1, maxEntries)
	normalizedIP := NormalizeAccessClientIP(clientIP)
	currentTime := float64(now.UnixNano()) / 1e9
	cutoff := currentTime - float64(lockout)

	var count int
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM access_failures WHERE last_failed_at <= ?`, cutoff); err != nil {
			return err
		}

		var prevCount int
		var firstFailedAt float64
		err := conn.QueryRowContext(
			ctx,
			`SELECT failure_count, first_failed_at FROM access_failures WHERE client_ip = ?`,
			normalizedIP,
		).Scan(&prevCount, &firstFailedAt)
		if errors.Is(err, sql.ErrNoRows) {
			count = 1
			firstFailedAt = currentTime
		} else if err != nil {
			return err
		} else {
			count = prevCount + 1
		}

		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO access_failures (client_ip, failure_count, first_failed_at, last_failed_at)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(client_ip) DO UPDATE SET
			   failure_count = excluded.failure_count,
			   first_failed_at = excluded.first_failed_at,
			   last_failed_at = excluded.last_failed_at`,
			normalizedIP, count, firstFailedAt, currentTime,
		); err != nil {
			return err
		}

		var overflow int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) - ? FROM access_failures`, maxSize).Scan(&overflow); err != nil {
			return err
		}
		if overflow > 0 {
			if _, err := conn.ExecContext(
				ctx,
				`DELETE FROM access_failures
				 WHERE client_ip IN (
				   SELECT client_ip FROM access_failures
				   ORDER BY last_failed_at ASC, client_ip ASC
				   LIMIT ?
				 )`,
				overflow,
			); err != nil {
				return err
			}
		}
		return nil
	}, db.WithMetricName("record_access_failure"))
	return count, err
}

// ClearAccessFailure deletes the access failure record for clientIP.
func (s *Store) ClearAccessFailure(ctx context.Context, clientIP string) (bool, error) {
	normalizedIP := NormalizeAccessClientIP(clientIP)
	var cleared bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM access_failures WHERE client_ip = ?`, normalizedIP)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		cleared = n > 0
		return nil
	}, db.WithMetricName("clear_access_failure"))
	return cleared, err
}
