package gallery

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// DefaultR2SyncBatchSize mirrors GALLERY_SYNC_BATCH_SIZE = 500.
const DefaultR2SyncBatchSize = 500

// R2SyncCandidate represents one filename-unique local gallery row queued for R2 comparison.
type R2SyncCandidate struct {
	ID       string
	Filename string
	Bytes    int64
	SHA256   string
}

// R2SyncStateRecord represents a confirmed remote object row written to r2_sync_state.
type R2SyncStateRecord struct {
	Filename         string
	SHA256           string
	Bytes            int64
	Key              string
	ETag             string
	LastRemoteSeenAt string
}

const r2ChangedConditionSQL = `(
	state.filename IS NULL
	OR (local.sha256 IS NOT NULL AND COALESCE(state.sha256, '') != local.sha256)
	OR (local.bytes IS NOT NULL AND COALESCE(state.bytes, 0) != local.bytes)
	OR state.key != (? || local.filename)
)`

// CountGalleryR2SyncRows counts unique local filenames needing R2 comparison or upload.
func (s *Store) CountGalleryR2SyncRows(ctx context.Context, keyPrefix string, fullReconcile bool, startAfterFilename string) (int64, error) {
	var count int64
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		if fullReconcile {
			return conn.QueryRowContext(
				ctx,
				`SELECT COUNT(*) FROM (
					SELECT filename FROM gallery_entries
					WHERE filename IS NOT NULL AND trim(filename) != '' AND filename > ?
					GROUP BY filename
				)`,
				startAfterFilename,
			).Scan(&count)
		}
		return conn.QueryRowContext(
			ctx,
			`WITH local AS (
				SELECT MIN(id) AS id, filename, MAX(bytes) AS bytes, MAX(NULLIF(sha256, '')) AS sha256
				FROM gallery_entries
				WHERE filename IS NOT NULL AND trim(filename) != '' AND filename > ?
				GROUP BY filename
			)
			SELECT COUNT(*) FROM local
			LEFT JOIN r2_sync_state state ON state.filename = local.filename
			WHERE `+r2ChangedConditionSQL,
			startAfterFilename, keyPrefix,
		).Scan(&count)
	}, db.WithMetricName("count_gallery_r2_sync_rows"))
	return count, err
}

// StreamGalleryR2SyncBatches streams filename-unique batches into outCh until exhausted or ctx is cancelled.
func (s *Store) StreamGalleryR2SyncBatches(
	ctx context.Context,
	keyPrefix string,
	fullReconcile bool,
	startAfterFilename string,
	batchSize int,
	outCh chan<- []R2SyncCandidate,
) error {
	if batchSize <= 0 {
		batchSize = DefaultR2SyncBatchSize
	}
	lastFilename := startAfterFilename

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var batch []R2SyncCandidate
		err := s.db.Read(ctx, func(conn *sql.Conn) error {
			// db.Read may re-run this closure on SQLITE_BUSY: reset
			// accumulated state instead of appending duplicates.
			batch = batch[:0]
			var rows *sql.Rows
			var qErr error
			if fullReconcile {
				rows, qErr = conn.QueryContext(
					ctx,
					`SELECT MIN(id) AS id, filename, MAX(bytes) AS bytes, MAX(NULLIF(sha256, '')) AS sha256
					 FROM gallery_entries
					 WHERE filename IS NOT NULL AND trim(filename) != '' AND filename > ?
					 GROUP BY filename
					 ORDER BY filename ASC
					 LIMIT ?`,
					lastFilename, batchSize,
				)
			} else {
				rows, qErr = conn.QueryContext(
					ctx,
					`WITH local AS (
						SELECT MIN(id) AS id, filename, MAX(bytes) AS bytes, MAX(NULLIF(sha256, '')) AS sha256
						FROM gallery_entries
						WHERE filename IS NOT NULL AND trim(filename) != '' AND filename > ?
						GROUP BY filename
					)
					SELECT local.id, local.filename, local.bytes, local.sha256
					FROM local
					LEFT JOIN r2_sync_state state ON state.filename = local.filename
					WHERE `+r2ChangedConditionSQL+`
					ORDER BY local.filename ASC
					LIMIT ?`,
					lastFilename, keyPrefix, batchSize,
				)
			}
			if qErr != nil {
				return qErr
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var e R2SyncCandidate
				var bytesVal sql.NullInt64
				var shaVal sql.NullString
				if err := rows.Scan(&e.ID, &e.Filename, &bytesVal, &shaVal); err != nil {
					return err
				}
				e.Bytes = max(int64(0), bytesVal.Int64)
				e.SHA256 = shaVal.String
				batch = append(batch, e)
			}
			return rows.Err()
		}, db.WithMetricName("iter_gallery_r2_sync_rows"))
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		lastFilename = batch[len(batch)-1].Filename
		select {
		case <-ctx.Done():
			return ctx.Err()
		case outCh <- batch:
		}
		if len(batch) < batchSize {
			return nil
		}
	}
}

// MarkGalleryR2SyncState upserts confirmed remote objects into r2_sync_state.
func (s *Store) MarkGalleryR2SyncState(ctx context.Context, rows []R2SyncStateRecord, now time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	syncedAt := utils.UTCNow(now)
	return s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		for _, r := range rows {
			fn := strings.TrimSpace(r.Filename)
			key := strings.TrimSpace(r.Key)
			if fn == "" || key == "" {
				continue
			}
			var shaPtr, etagPtr *string
			if trimmed := strings.TrimSpace(r.SHA256); trimmed != "" {
				shaPtr = &trimmed
			}
			if trimmed := strings.TrimSpace(r.ETag); trimmed != "" {
				etagPtr = &trimmed
			}
			lastSeen := strings.TrimSpace(r.LastRemoteSeenAt)
			if lastSeen == "" {
				lastSeen = syncedAt
			}
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO r2_sync_state (filename, sha256, bytes, key, etag, last_remote_seen_at, synced_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(filename) DO UPDATE SET
				   sha256 = excluded.sha256,
				   bytes = excluded.bytes,
				   key = excluded.key,
				   etag = excluded.etag,
				   last_remote_seen_at = excluded.last_remote_seen_at,
				   synced_at = excluded.synced_at`,
				fn, shaPtr, max(int64(0), r.Bytes), key, etagPtr, lastSeen, syncedAt,
			); err != nil {
				return err
			}
		}
		return nil
	}, db.WithMetricName("mark_gallery_r2_sync_state"))
}
