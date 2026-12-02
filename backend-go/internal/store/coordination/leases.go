package coordination

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func acquireBackgroundLeaseOnConn(
	ctx context.Context,
	conn *sql.Conn,
	name, owner, leaseExpiresAt, nowStr string,
	completedTTL *time.Duration,
) (bool, error) {
	var activeOwner string
	var activeUntil string
	var completedAt sql.NullString
	err := conn.QueryRowContext(
		ctx,
		`SELECT owner, lease_expires_at, completed_at FROM background_leases WHERE name = ?`,
		name,
	).Scan(&activeOwner, &activeUntil, &completedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil {
		if completedTTL != nil && completedAt.Valid && completedAt.String != "" {
			nowDT, ok := db.CoerceISODatetime(nowStr)
			if !ok {
				nowDT = time.Now().UTC()
			}
			ttl := max(time.Duration(0), *completedTTL)
			cutoff := utils.UTCNow(nowDT.Add(-ttl))
			if completedAt.String > cutoff {
				return false, nil
			}
		}
		if activeUntil > nowStr && activeOwner != owner {
			return false, nil
		}
	}

	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO background_leases (name, owner, lease_expires_at, updated_at, completed_at)
		 VALUES (?, ?, ?, ?, NULL)
		 ON CONFLICT(name) DO UPDATE SET
		   owner = excluded.owner,
		   lease_expires_at = excluded.lease_expires_at,
		   updated_at = excluded.updated_at,
		   completed_at = NULL`,
		name, owner, leaseExpiresAt, nowStr,
	); err != nil {
		return false, err
	}
	return true, nil
}

// AcquireBackgroundLease acquires or renews a singleton background lease in SQLite.
func (s *Store) AcquireBackgroundLease(
	ctx context.Context,
	name, owner string,
	leaseExpiresAt time.Time,
	now time.Time,
	completedTTL *time.Duration,
) (bool, error) {
	normName := strings.TrimSpace(name)
	normOwner := strings.TrimSpace(owner)
	if normName == "" || normOwner == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	var acquired bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var err error
		acquired, err = acquireBackgroundLeaseOnConn(ctx, conn, normName, normOwner, expStr, nowStr, completedTTL)
		return err
	}, db.WithMetricName("acquire_background_lease"))
	return acquired, err
}

// CompleteBackgroundLease marks a singleton lease completed if owned by owner.
func (s *Store) CompleteBackgroundLease(ctx context.Context, name, owner string, now time.Time) (bool, error) {
	normName := strings.TrimSpace(name)
	normOwner := strings.TrimSpace(owner)
	if normName == "" || normOwner == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE background_leases
			 SET lease_expires_at = ?, updated_at = ?, completed_at = ?
			 WHERE name = ? AND owner = ?`,
			nowStr, nowStr, nowStr, normName, normOwner,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	}, db.WithMetricName("complete_background_lease"))
	return ok, err
}

// ReleaseBackgroundLease expires a background lease immediately if still owned by owner.
func (s *Store) ReleaseBackgroundLease(ctx context.Context, name, owner string, now time.Time) (bool, error) {
	normName := strings.TrimSpace(name)
	normOwner := strings.TrimSpace(owner)
	if normName == "" || normOwner == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE background_leases
			 SET lease_expires_at = ?, updated_at = ?
			 WHERE name = ? AND owner = ?`,
			nowStr, nowStr, normName, normOwner,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	}, db.WithMetricName("release_background_lease"))
	return ok, err
}

// AcquireBackgroundSlot acquires one of slotCount named background slots (`<prefix>:<index>`).
func (s *Store) AcquireBackgroundSlot(
	ctx context.Context,
	namePrefix, owner string,
	slotCount int,
	leaseExpiresAt, now time.Time,
) (string, error) {
	normPrefix := strings.TrimRight(strings.TrimSpace(namePrefix), ":")
	normOwner := strings.TrimSpace(owner)
	if normPrefix == "" || normOwner == "" {
		return "", nil
	}
	slots := max(1, slotCount)
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)

	var acquiredName string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		for idx := 0; idx < slots; idx++ {
			name := fmt.Sprintf("%s:%d", normPrefix, idx)
			ok, err := acquireBackgroundLeaseOnConn(ctx, conn, name, normOwner, expStr, nowStr, nil)
			if err != nil {
				return err
			}
			if ok {
				acquiredName = name
				return nil
			}
		}
		return nil
	}, db.WithMetricName("acquire_background_slot"))
	return acquiredName, err
}

// RenewBackgroundSlot extends an unexpired, uncompleted background slot owned by owner.
func (s *Store) RenewBackgroundSlot(ctx context.Context, name, owner string, leaseExpiresAt, now time.Time) (bool, error) {
	normName := strings.TrimSpace(name)
	normOwner := strings.TrimSpace(owner)
	if normName == "" || normOwner == "" {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	var renewed bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE background_leases
			 SET lease_expires_at = ?, updated_at = ?
			 WHERE name = ? AND owner = ? AND lease_expires_at > ? AND completed_at IS NULL`,
			expStr, nowStr, normName, normOwner, nowStr,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		renewed = n > 0
		return nil
	}, db.WithMetricName("renew_background_slot"))
	return renewed, err
}

// ReleaseBackgroundSlot releases a background concurrency slot.
func (s *Store) ReleaseBackgroundSlot(ctx context.Context, name, owner string, now time.Time) (bool, error) {
	return s.ReleaseBackgroundLease(ctx, name, owner, now)
}
