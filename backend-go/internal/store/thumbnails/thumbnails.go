package thumbnails

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const (
	// DefaultLeaseSeconds matches THUMBNAIL_JOB_LEASE_SECONDS = 600.
	DefaultLeaseSeconds = 600
	// DefaultCPUSlotLeaseSeconds matches THUMBNAIL_CPU_SLOT_LEASE_SECONDS = 600.
	DefaultCPUSlotLeaseSeconds = 600
	// DefaultMaxAttempts matches THUMBNAIL_JOB_MAX_ATTEMPTS = 3.
	DefaultMaxAttempts = 3
)

// ThumbnailJob mirrors one row of thumbnail_jobs.
type ThumbnailJob struct {
	Filename       string
	Status         string
	Attempts       int
	LeaseOwner     *string
	LeaseExpiresAt *string
	CreatedAt      string
	UpdatedAt      string
	Error          *string
}

// Store provides SQLite operations on thumbnail_jobs and thumbnail file helpers.
type Store struct {
	db       *db.DB
	cfgStore *config.Store
}

// NewStore creates a thumbnails Store.
func NewStore(database *db.DB, cfgStore *config.Store) *Store {
	return &Store{db: database, cfgStore: cfgStore}
}

// enqueueThumbnailJobSQL re-queues a thumbnail job; prepared once per batch by
// EnqueueOnConn instead of re-parsing the statement for every filename.
const enqueueThumbnailJobSQL = `INSERT INTO thumbnail_jobs (filename, status, attempts, lease_owner, lease_expires_at, created_at, updated_at, error)
			 VALUES (?, 'queued', 0, NULL, NULL, ?, ?, NULL)
			 ON CONFLICT(filename) DO UPDATE SET
			   status = 'queued',
			   lease_owner = NULL,
			   lease_expires_at = NULL,
			   updated_at = excluded.updated_at,
			   error = NULL`

// FilterExistingImageFiles returns the deduplicated subset of filenames that
// exist as regular image files under imagesDir. It performs the per-file
// filesystem stats so callers can run it BEFORE opening a write transaction.
func FilterExistingImageFiles(imagesDir string, filenames []string) []string {
	resolvedImagesDir, dirOK := media.ResolveSafeDir(imagesDir)
	if !dirOK {
		return nil
	}
	var candidates []string
	seen := make(map[string]struct{}, len(filenames))
	for _, fn := range filenames {
		norm := strings.TrimSpace(fn)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		_, ok, regular := media.SafePathInResolvedDir(resolvedImagesDir, norm, media.ImageFileExtensions)
		if !ok || !regular {
			continue
		}
		seen[norm] = struct{}{}
		candidates = append(candidates, norm)
	}
	return candidates
}

// EnqueueOnConn enqueues thumbnail jobs for every filename that exists as a
// regular image file under imagesDir.
func EnqueueOnConn(ctx context.Context, conn *sql.Conn, imagesDir string, filenames []string, now time.Time) error {
	return EnqueuePreparedOnConn(ctx, conn, FilterExistingImageFiles(imagesDir, filenames), now)
}

// EnqueuePreparedOnConn enqueues thumbnail jobs for filenames already verified
// on disk (see FilterExistingImageFiles); it performs no filesystem work.
func EnqueuePreparedOnConn(ctx context.Context, conn *sql.Conn, filenames []string, now time.Time) error {
	candidates := filenames
	if len(candidates) == 0 {
		return nil
	}

	nowStr := utils.UTCNow(now)
	existing := make(map[string]struct {
		status    string
		expiresAt string
	}, len(candidates))

	for _, chunk := range db.IterSQLiteInChunks(candidates, db.DefaultInClauseChunkSize) {
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, c := range chunk {
			args[i] = c
		}
		rows, err := conn.QueryContext(
			ctx,
			`SELECT filename, status, lease_expires_at FROM thumbnail_jobs WHERE filename IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var fn, status string
			var exp sql.NullString
			if err := rows.Scan(&fn, &status, &exp); err != nil {
				_ = rows.Close()
				return err
			}
			existing[fn] = struct {
				status    string
				expiresAt string
			}{status: status, expiresAt: exp.String}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}

	stmt, err := conn.PrepareContext(ctx, enqueueThumbnailJobSQL)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, fn := range candidates {
		if ex, ok := existing[fn]; ok {
			if ex.status == "success" {
				continue
			}
			if ex.status == "running" && ex.expiresAt > nowStr {
				continue
			}
		}
		if _, err := stmt.ExecContext(ctx, fn, nowStr, nowStr); err != nil {
			return err
		}
	}
	return nil
}

// Enqueue enqueues one image filename for asynchronous thumbnail generation.
func (s *Store) Enqueue(ctx context.Context, filename string, force bool, now time.Time) (bool, error) {
	cfg := s.cfgStore.Load()
	norm := strings.TrimSpace(filename)
	_, ok, regular := media.SafeImageFileForConfig(cfg, norm)
	if norm == "" || !ok || !regular {
		return false, nil
	}
	nowStr := utils.UTCNow(now)
	var enqueued bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if !force {
			var status string
			var exp sql.NullString
			err := conn.QueryRowContext(ctx, `SELECT status, lease_expires_at FROM thumbnail_jobs WHERE filename = ?`, norm).Scan(&status, &exp)
			if err == nil {
				if status == "success" || (status == "running" && exp.String > nowStr) {
					return nil
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO thumbnail_jobs (filename, status, attempts, lease_owner, lease_expires_at, created_at, updated_at, error)
			 VALUES (?, 'queued', 0, NULL, NULL, ?, ?, NULL)
			 ON CONFLICT(filename) DO UPDATE SET
			   status = 'queued',
			   lease_owner = NULL,
			   lease_expires_at = NULL,
			   updated_at = excluded.updated_at,
			   error = NULL`,
			norm, nowStr, nowStr,
		); err != nil {
			return err
		}
		enqueued = true
		return nil
	}, db.WithMetricName("enqueue_thumbnail_job"))
	return enqueued, err
}

// HasClaimableJob performs a read-only check for queued or lease-expired thumbnail work.
func (s *Store) HasClaimableJob(ctx context.Context, now time.Time) (bool, error) {
	nowStr := utils.UTCNow(now)
	var has bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var one int
		err := conn.QueryRowContext(
			ctx,
			`SELECT 1 FROM thumbnail_jobs WHERE status = 'queued' OR (status = 'running' AND lease_expires_at <= ?) LIMIT 1`,
			nowStr,
		).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		has = true
		return nil
	}, db.WithMetricName("has_claimable_thumbnail_job"))
	return has, err
}

// ClaimNextJob claims the oldest queued or expired-lease running thumbnail job.
func (s *Store) ClaimNextJob(ctx context.Context, owner string, leaseExpiresAt, now time.Time) (*ThumbnailJob, error) {
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	var claimed *ThumbnailJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var fn, createdAt string
		var attempts int
		err := conn.QueryRowContext(
			ctx,
			`SELECT filename, attempts, created_at FROM thumbnail_jobs
			 WHERE status = 'queued' OR (status = 'running' AND lease_expires_at <= ?)
			 ORDER BY created_at ASC, filename ASC
			 LIMIT 1`,
			nowStr,
		).Scan(&fn, &attempts, &createdAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE thumbnail_jobs
			 SET status = 'running', attempts = attempts + 1, lease_owner = ?, lease_expires_at = ?, updated_at = ?, error = NULL
			 WHERE filename = ?`,
			owner, expStr, nowStr, fn,
		); err != nil {
			return err
		}
		lo := owner
		le := expStr
		claimed = &ThumbnailJob{
			Filename:       fn,
			Status:         "running",
			Attempts:       attempts + 1,
			LeaseOwner:     &lo,
			LeaseExpiresAt: &le,
			CreatedAt:      createdAt,
			UpdatedAt:      nowStr,
		}
		return nil
	}, db.WithMetricName("claim_next_thumbnail_job"))
	return claimed, err
}

// ClaimJobs claims up to limit oldest queued or expired-lease running thumbnail jobs
// in one write transaction, assigning a distinct lease_owner per job.
func (s *Store) ClaimJobs(ctx context.Context, ownerPrefix string, limit int, leaseExpiresAt, now time.Time) ([]*ThumbnailJob, error) {
	limit = max(1, limit)
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(leaseExpiresAt)
	var claimed []*ThumbnailJob
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		type candidate struct {
			fn        string
			attempts  int
			createdAt string
		}
		rows, err := conn.QueryContext(
			ctx,
			`SELECT filename, attempts, created_at FROM thumbnail_jobs
			 WHERE status = 'queued' OR (status = 'running' AND lease_expires_at <= ?)
			 ORDER BY created_at ASC, filename ASC
			 LIMIT ?`,
			nowStr, limit,
		)
		if err != nil {
			return err
		}
		var items []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.fn, &c.attempts, &c.createdAt); err != nil {
				_ = rows.Close()
				return err
			}
			items = append(items, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(items) == 0 {
			return nil
		}

		stmt, err := conn.PrepareContext(
			ctx,
			`UPDATE thumbnail_jobs
			 SET status = 'running', attempts = attempts + 1, lease_owner = ?, lease_expires_at = ?, updated_at = ?, error = NULL
			 WHERE filename = ?`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		claimed = make([]*ThumbnailJob, 0, len(items))
		for _, item := range items {
			jobOwner := ownerPrefix + ":" + item.fn
			if _, err := stmt.ExecContext(ctx, jobOwner, expStr, nowStr, item.fn); err != nil {
				return err
			}
			lo := jobOwner
			le := expStr
			claimed = append(claimed, &ThumbnailJob{
				Filename:       item.fn,
				Status:         "running",
				Attempts:       item.attempts + 1,
				LeaseOwner:     &lo,
				LeaseExpiresAt: &le,
				CreatedAt:      item.createdAt,
				UpdatedAt:      nowStr,
			})
		}
		return nil
	}, db.WithMetricName("claim_thumbnail_jobs"))
	return claimed, err
}

// CompleteJob removes the thumbnail_jobs row owned by owner.
func (s *Store) CompleteJob(ctx context.Context, filename, owner string) (bool, error) {
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM thumbnail_jobs WHERE filename = ? AND lease_owner = ?`, filename, owner)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	}, db.WithMetricName("complete_thumbnail_job"))
	return ok, err
}

// CompleteJobWithThumbnail persists thumbnail_filename and removes the owned thumbnail_jobs row in one WriteTx.
func (s *Store) CompleteJobWithThumbnail(ctx context.Context, filename, owner, thumbFilename string) (bool, error) {
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE gallery_entries SET thumbnail_filename = ? WHERE filename = ?`, thumbFilename, filename); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `DELETE FROM thumbnail_jobs WHERE filename = ? AND lease_owner = ?`, filename, owner)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n > 0
		return nil
	}, db.WithMetricName("complete_thumbnail_job"))
	return ok, err
}

// FailJob deletes the row after maxAttempts failures, otherwise resets status='queued'.
func (s *Store) FailJob(ctx context.Context, filename, owner, errMsg string, maxAttempts int, now time.Time) (bool, error) {
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	if len(errMsg) > 1000 {
		errMsg = errMsg[:1000]
	}
	nowStr := utils.UTCNow(now)
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var attempts int
		err := conn.QueryRowContext(ctx, `SELECT attempts FROM thumbnail_jobs WHERE filename = ? AND lease_owner = ?`, filename, owner).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if attempts >= maxAttempts {
			res, err := conn.ExecContext(ctx, `DELETE FROM thumbnail_jobs WHERE filename = ? AND lease_owner = ?`, filename, owner)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			ok = n > 0
			return nil
		}
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE thumbnail_jobs SET status = 'queued', lease_owner = NULL, lease_expires_at = NULL, updated_at = ?, error = ?
			 WHERE filename = ? AND lease_owner = ?`,
			nowStr, errMsg, filename, owner,
		); err != nil {
			return err
		}
		ok = true
		return nil
	}, db.WithMetricName("fail_thumbnail_job"))
	return ok, err
}

// DeleteThumbnailFile removes the cached thumbnail file on disk if present.
func DeleteThumbnailFile(thumbsDir, imageFilename string) {
	thumbName, ok := media.ThumbnailFilenameForImage(imageFilename)
	if !ok {
		return
	}
	p, ok := media.SafeThumbnailPath(thumbsDir, thumbName)
	if !ok {
		return
	}
	_ = os.Remove(p)
}

// WriteThumbnailTempAndPromote atomically writes webpBytes to thumbsDir/<thumbName> via temp file + rename.
func WriteThumbnailTempAndPromote(thumbsDir, thumbName string, webpBytes []byte) (string, error) {
	targetPath, ok := media.SafeThumbnailPath(thumbsDir, thumbName)
	if !ok {
		return "", errors.New("invalid thumbnail path")
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(targetPath), "."+strings.TrimSuffix(filepath.Base(targetPath), media.ThumbnailExtension)+"-*"+media.ThumbnailExtension+".tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(webpBytes); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return targetPath, nil
}
