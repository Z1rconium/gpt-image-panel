package gallery

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/thumbnails"
)

const importBatchSize = 50

// ExportRow pairs a GalleryEntry with its cached sha256 digest for archive export.
type ExportRow struct {
	Entry  galleryschema.GalleryEntry
	SHA256 *string
}

// ImportRecord represents one validated archive image already staged on disk, awaiting
// promotion to its final filename and DB insertion. TempPath ownership transfers to the
// import batch; records that fail to import keep their TempPath for CleanupImportRecords.
type ImportRecord struct {
	SourceID string
	Entry    map[string]any
	TempPath string
	Bytes    int64
	SHA256   string
	Width    int
	Height   int
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// InvalidateLocalCaches clears in-memory count, total_bytes, and filter_options caches.
func (s *Store) InvalidateLocalCaches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.countCache = make(map[string]cachedInt64)
	s.countCacheOrder = nil
	s.totalBytesCache = make(map[string]cachedInt64)
	s.totalBytesCacheOrder = nil
	s.bothStatsCache = make(map[string]cachedBothStats)
	s.bothStatsCacheOrder = nil
	s.noMatchCache = make(map[string]cachedInt64)
	s.noMatchCacheOrder = nil
	s.filterCacheSet = false
}

// bumpGalleryVersionOnConn increments gallery_version, invalidating every
// version-keyed cache (in-memory counts, filter options, anchor lookups),
// and opportunistically recycles a small bounded batch of anchors the bump
// stranded under older versions.
func bumpGalleryVersionOnConn(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO gallery_meta (key, value) VALUES ('gallery_version', '1')
		 ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(COALESCE(value, '0') AS INTEGER) + 1 AS TEXT)`,
	); err != nil {
		return err
	}
	curVer, err := db.GetGalleryVersion(ctx, conn)
	if err != nil {
		return err
	}
	recycleStaleGalleryPageAnchorsOnConn(ctx, conn, curVer)
	return nil
}

// invalidateGalleryQueryCachesOnConn bumps the version AND clears deep-page
// anchors. Reserve the full clear for mutations that reorder rows or change
// filter fields (favorite/model/size/created_at/sort_seq/filename) and for
// table rebuilds (imports, delete-all, collections): there the anchor rows
// are wrong as navigation keys and the clear bounds the table.
//
// Insert-like changes (a new image lands at sort_seq = max+1 on top) and
// deletions only bump the version: existing (sort_seq, id) anchor keysets
// stay valid, version-keyed lookups safely skip stale rows, and per-query
// pruning plus the next full clear reclaim them.
func invalidateGalleryQueryCachesOnConn(ctx context.Context, conn *sql.Conn) error {
	if err := bumpGalleryVersionOnConn(ctx, conn); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `DELETE FROM gallery_page_anchors`)
	return err
}

type filterOptionKey struct {
	kind  string
	value string
}

func addFilterOptionDeltas(deltas map[filterOptionKey]int, model, preset, size sql.NullString, delta int) {
	if delta == 0 {
		return
	}
	add := func(kind string, val sql.NullString) {
		if !val.Valid {
			return
		}
		trimmed := strings.TrimSpace(val.String)
		if trimmed != "" {
			deltas[filterOptionKey{kind: kind, value: trimmed}] += delta
		}
	}
	add("model", model)
	add("preset", preset)
	add("size", size)
}

func addFilterOptionMapDeltas(deltas map[filterOptionKey]int, m map[string]any, delta int) {
	if delta == 0 || m == nil {
		return
	}
	for _, pair := range []struct {
		kind string
		col  string
	}{
		{"model", "model"},
		{"preset", "api_preset_name"},
		{"size", "size"},
	} {
		if v, ok := m[pair.col].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				deltas[filterOptionKey{kind: pair.kind, value: trimmed}] += delta
			}
		}
	}
}

func applyFilterOptionDeltasOnConn(ctx context.Context, conn *sql.Conn, deltas map[filterOptionKey]int) error {
	nowStr := utils.UTCNow(time.Now().UTC())
	for k, delta := range deltas {
		if delta > 0 {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_filter_options (kind, value, ref_count, updated_at) VALUES (?, ?, ?, ?)
				 ON CONFLICT(kind, value) DO UPDATE SET ref_count = ref_count + excluded.ref_count, updated_at = excluded.updated_at`,
				k.kind, k.value, delta, nowStr,
			); err != nil {
				return err
			}
		} else if delta < 0 {
			if _, err := conn.ExecContext(
				ctx,
				`UPDATE gallery_filter_options SET ref_count = ref_count + ?, updated_at = ? WHERE kind = ? AND value = ?`,
				delta, nowStr, k.kind, k.value,
			); err != nil {
				return err
			}
			if _, err := conn.ExecContext(
				ctx,
				`DELETE FROM gallery_filter_options WHERE kind = ? AND value = ? AND ref_count <= 0`,
				k.kind, k.value,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func deleteAuxiliaryRowsForFilenamesOnConn(ctx context.Context, conn *sql.Conn, filenames []string) error {
	for _, chunk := range db.IterSQLiteInChunks(filenames, db.DefaultInClauseChunkSize) {
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, f := range chunk {
			args[i] = f
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM thumbnail_jobs WHERE filename IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM r2_sync_state WHERE filename IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func deleteGalleryFilesAfterCommit(cfg *config.Config, filenames []string) int {
	deletedCount := 0
	for _, fn := range filenames {
		if imgPath, ok := media.SafeImagePath(cfg.ImagesDir, fn); ok {
			if err := os.Remove(imgPath); err == nil {
				deletedCount++
			}
		}
		thumbnails.DeleteThumbnailFile(cfg.ThumbnailsDir, fn)
	}
	return deletedCount
}

// UpdateGalleryFavorite updates favorite on a single gallery entry and returns the hydrated entry (or nil if not found).
func (s *Store) UpdateGalleryFavorite(ctx context.Context, imageID string, favorite bool) (*galleryschema.GalleryEntry, error) {
	cfg := s.db.Config()
	favInt := 0
	if favorite {
		favInt = 1
	}
	var out *galleryschema.GalleryEntry
	var thumbStatus map[string]string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(
			ctx,
			`UPDATE gallery_entries SET favorite = ? WHERE id = ? RETURNING `+galleryColumnsSQL,
			favInt, imageID,
		)
		r, err := scanGalleryRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := invalidateGalleryQueryCachesOnConn(ctx, conn); err != nil {
			return err
		}
		thumbMap, err := s.getThumbnailStatusMapOnConn(ctx, conn, []galleryRow{r})
		if err != nil {
			return err
		}
		// Hydration stats the thumbnail files; keep that filesystem work out
		// of the write transaction (AddValidatedToGallery is the reference).
		out = &r.entry
		thumbStatus = thumbMap
		return nil
	}, db.WithMetricName("update_gallery_favorite"))
	if out != nil {
		hydrateEntry(cfg, out, thumbStatus, time.Now().UTC())
		s.InvalidateLocalCaches()
	}
	return out, err
}

// UpdateGalleryEntriesFavorite updates favorite for explicit imageIDs and returns matched count.
func (s *Store) UpdateGalleryEntriesFavorite(ctx context.Context, imageIDs []string, favorite bool) (int, error) {
	uniqueIDs := db.UniqueSQLiteValues(imageIDs)
	if len(uniqueIDs) == 0 {
		return 0, nil
	}
	favInt := 0
	if favorite {
		favInt = 1
	}
	// A single UPDATE per chunk reports the matched rows via RowsAffected,
	// avoiding the extra SELECT id IN (...) pass.
	matchedCount := 0
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		matchedCount = 0
		for _, chunk := range db.IterSQLiteInChunks(uniqueIDs, db.DefaultInClauseChunkSize) {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, 0, len(chunk)+1)
			args = append(args, favInt)
			for _, id := range chunk {
				args = append(args, id)
			}
			res, err := conn.ExecContext(ctx, `UPDATE gallery_entries SET favorite = ? WHERE id IN (`+placeholders+`)`, args...)
			if err != nil {
				return err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			matchedCount += int(affected)
		}
		if matchedCount == 0 {
			return nil
		}
		return invalidateGalleryQueryCachesOnConn(ctx, conn)
	}, db.WithMetricName("update_gallery_entries_favorite"))
	if matchedCount > 0 {
		s.InvalidateLocalCaches()
	}
	return matchedCount, err
}

// UpdateGalleryEntriesFavoriteByFilters updates favorite for entries matching filters and returns matched count.
func (s *Store) UpdateGalleryEntriesFavoriteByFilters(ctx context.Context, filters *Filters, favorite bool) (int, error) {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	favInt := 0
	if favorite {
		favInt = 1
	}
	var matchedCount int
	var updated bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`+whereSQL, params...).Scan(&matchedCount); err != nil {
			return err
		}
		if matchedCount <= 0 {
			return nil
		}
		updateWhere := combineWhere(whereSQL, "favorite != ?")
		args := make([]any, 0, len(params)+2)
		args = append(args, favInt)
		args = append(args, params...)
		args = append(args, favInt)
		res, err := conn.ExecContext(ctx, `UPDATE gallery_entries SET favorite = ? `+updateWhere, args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			updated = true
			return invalidateGalleryQueryCachesOnConn(ctx, conn)
		}
		return nil
	}, db.WithMetricName("update_gallery_entries_favorite_by_filters"))
	if updated {
		s.InvalidateLocalCaches()
	}
	return matchedCount, err
}

func findUnreferencedFilenamesOnConn(ctx context.Context, conn *sql.Conn, removed []string) ([]string, error) {
	if len(removed) == 0 {
		return nil, nil
	}
	stillReferenced := make(map[string]bool)
	for _, chunk := range db.IterSQLiteInChunks(removed, db.DefaultInClauseChunkSize) {
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, fn := range chunk {
			args[i] = fn
		}
		rows, err := conn.QueryContext(ctx, `SELECT DISTINCT filename FROM gallery_entries WHERE filename IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var fn sql.NullString
			if err := rows.Scan(&fn); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if fn.Valid && fn.String != "" {
				stillReferenced[fn.String] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	var toDelete []string
	for _, fn := range db.UniqueSQLiteValues(removed) {
		if !stillReferenced[fn] {
			toDelete = append(toDelete, fn)
		}
	}
	return toDelete, nil
}

// DeleteGalleryImage deletes one entry by ID and its unreferenced files on disk.
func (s *Store) DeleteGalleryImage(ctx context.Context, imageID string) (bool, int, error) {
	cnt, files, err := s.DeleteGalleryImages(ctx, []string{imageID})
	return cnt > 0, files, err
}

// DeleteGalleryImages deletes entries by IDs and removes unreferenced files after commit.
func (s *Store) DeleteGalleryImages(ctx context.Context, imageIDs []string) (int, int, error) {
	uniqueIDs := db.UniqueSQLiteValues(imageIDs)
	if len(uniqueIDs) == 0 {
		return 0, 0, nil
	}
	cfg := s.db.Config()
	var removedIDs []string
	var filesToDelete []string

	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		type delRow struct {
			id, fn              string
			model, preset, size sql.NullString
		}
		var rowsList []delRow
		for _, chunk := range db.IterSQLiteInChunks(uniqueIDs, db.DefaultInClauseChunkSize) {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			rows, err := conn.QueryContext(
				ctx,
				`SELECT id, filename, model, api_preset_name, size FROM gallery_entries WHERE id IN (`+placeholders+`)`,
				args...,
			)
			if err != nil {
				return err
			}
			for rows.Next() {
				var dr delRow
				if err := rows.Scan(&dr.id, &dr.fn, &dr.model, &dr.preset, &dr.size); err != nil {
					_ = rows.Close()
					return err
				}
				rowsList = append(rowsList, dr)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()
		}
		if len(rowsList) == 0 {
			return nil
		}

		deltas := make(map[filterOptionKey]int)
		var removedFNs []string
		for _, dr := range rowsList {
			removedIDs = append(removedIDs, dr.id)
			if dr.fn != "" {
				removedFNs = append(removedFNs, dr.fn)
			}
			addFilterOptionDeltas(deltas, dr.model, dr.preset, dr.size, -1)
		}
		for _, chunk := range db.IterSQLiteInChunks(removedIDs, db.DefaultInClauseChunkSize) {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM gallery_entries WHERE id IN (`+placeholders+`)`, args...); err != nil {
				return err
			}
		}
		if err := applyFilterOptionDeltasOnConn(ctx, conn, deltas); err != nil {
			return err
		}
		// Deletions keep anchor keysets valid: only bump the version instead
		// of wiping the anchor table on every remove.
		if err := bumpGalleryVersionOnConn(ctx, conn); err != nil {
			return err
		}
		var err error
		filesToDelete, err = findUnreferencedFilenamesOnConn(ctx, conn, removedFNs)
		if err != nil {
			return err
		}
		return deleteAuxiliaryRowsForFilenamesOnConn(ctx, conn, filesToDelete)
	}, db.WithMetricName("delete_gallery_images"))
	if err != nil {
		return 0, 0, err
	}
	if len(removedIDs) > 0 {
		s.InvalidateLocalCaches()
	}
	deletedFiles := deleteGalleryFilesAfterCommit(cfg, filesToDelete)
	return len(removedIDs), deletedFiles, nil
}

// deleteFilterSetDDL is the temp ID set DeleteGalleryImagesByFilters fills in
// keyset batches before running the delete as one set-based statement. It
// lives on the single pooled write connection; the write permit serializes its
// users, and every attempt clears it on entry and drops it on the way out.
const deleteFilterSetDDL = `CREATE TEMP TABLE IF NOT EXISTS delete_filter_ids (
	id TEXT PRIMARY KEY,
	sort_seq INTEGER,
	filename TEXT NOT NULL DEFAULT '',
	model TEXT,
	api_preset_name TEXT,
	size TEXT
)`

// DeleteGalleryImagesByFilters deletes matching entries and removes unreferenced files after commit.
//
// The delete stays one atomic write transaction (the sync API contract), but
// the lock hold is shortened: matching IDs are collected into a temp set with
// one INSERT..SELECT per keyset batch, then the counter updates, the row
// delete and the file-name work all run as set-based SQL against the set
// instead of paging full row metadata through Go and deleting chunk by chunk.
func (s *Store) DeleteGalleryImagesByFilters(ctx context.Context, filters *Filters) (int, int, error) {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	cfg := s.db.Config()
	removedCount := 0
	var filesToDelete []string

	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		// SQLite-busy retries re-invoke this closure from scratch: clear the
		// temp set and the collected results before refilling.
		if _, err := conn.ExecContext(ctx, deleteFilterSetDDL); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM delete_filter_ids`); err != nil {
			return err
		}
		defer func() {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.delete_filter_ids`)
		}()
		removedCount = 0
		filesToDelete = nil

		const batchSize = 500
		var lastSeq *int64
		var lastID *string
		collected := 0
		for {
			curWhere := whereSQL
			curArgs := append([]any(nil), params...)
			if lastSeq != nil && lastID != nil {
				curWhere = combineWhere(whereSQL, "(sort_seq, id) < (?, ?)")
				curArgs = append(curArgs, *lastSeq, *lastID)
			}
			curArgs = append(curArgs, batchSize)
			res, err := conn.ExecContext(
				ctx,
				`INSERT INTO delete_filter_ids (id, sort_seq, filename, model, api_preset_name, size)
				 SELECT id, sort_seq, filename, model, api_preset_name, size FROM gallery_entries`+curWhere+` ORDER BY sort_seq DESC, id DESC LIMIT ?`,
				curArgs...,
			)
			if err != nil {
				return err
			}
			inserted, _ := res.RowsAffected()
			collected += int(inserted)
			if inserted < batchSize {
				break
			}
			// Batches run in descending key order, so the set's minimum is the
			// tail of the batch just inserted.
			var tailSeq sql.NullInt64
			var tailID string
			if err := conn.QueryRowContext(
				ctx,
				`SELECT sort_seq, id FROM delete_filter_ids ORDER BY sort_seq ASC, id ASC LIMIT 1`,
			).Scan(&tailSeq, &tailID); err != nil {
				return err
			}
			if !tailSeq.Valid {
				// A NULL sort_seq cannot take part in the row-value keyset
				// predicate; stop paging rather than re-selecting the batch.
				break
			}
			seq := tailSeq.Int64
			lastSeq, lastID = &seq, &tailID
		}
		if collected == 0 {
			return nil
		}

		deltas := make(map[filterOptionKey]int)
		rows, err := conn.QueryContext(ctx,
			`SELECT model, api_preset_name, size, COUNT(*) FROM delete_filter_ids GROUP BY model, api_preset_name, size`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var model, preset, size sql.NullString
			var n int64
			if err := rows.Scan(&model, &preset, &size, &n); err != nil {
				_ = rows.Close()
				return err
			}
			addFilterOptionDeltas(deltas, model, preset, size, -int(n))
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		var removedFNs []string
		fnRows, err := conn.QueryContext(ctx, `SELECT DISTINCT filename FROM delete_filter_ids WHERE filename != ''`)
		if err != nil {
			return err
		}
		for fnRows.Next() {
			var fn string
			if err := fnRows.Scan(&fn); err != nil {
				_ = fnRows.Close()
				return err
			}
			removedFNs = append(removedFNs, fn)
		}
		if err := fnRows.Err(); err != nil {
			_ = fnRows.Close()
			return err
		}
		_ = fnRows.Close()

		del, err := conn.ExecContext(ctx, `DELETE FROM gallery_entries WHERE id IN (SELECT id FROM delete_filter_ids)`)
		if err != nil {
			return err
		}
		removed, _ := del.RowsAffected()
		removedCount = int(removed)

		if err := applyFilterOptionDeltasOnConn(ctx, conn, deltas); err != nil {
			return err
		}
		// Deletions keep anchor keysets valid: only bump the version instead
		// of wiping the anchor table on every remove.
		if err := bumpGalleryVersionOnConn(ctx, conn); err != nil {
			return err
		}
		filesToDelete, err = findUnreferencedFilenamesOnConn(ctx, conn, removedFNs)
		if err != nil {
			return err
		}
		return deleteAuxiliaryRowsForFilenamesOnConn(ctx, conn, filesToDelete)
	}, db.WithMetricName("delete_gallery_images_by_filters"))
	if err != nil {
		return 0, 0, err
	}
	if removedCount > 0 {
		s.InvalidateLocalCaches()
	}
	deletedFiles := deleteGalleryFilesAfterCommit(cfg, filesToDelete)
	return removedCount, deletedFiles, nil
}

// DeleteAllGalleryImages deletes all gallery entries, clears filter/thumb/sync tables, and deletes image files.
func (s *Store) DeleteAllGalleryImages(ctx context.Context) (int, int, error) {
	cfg := s.db.Config()
	diskFilenames := scanImageFiles(cfg.ImagesDir)
	var total int
	var referenced map[string]bool

	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`).Scan(&total); err != nil {
			return err
		}
		var err error
		referenced, err = getAllFilenamesOnConn(ctx, conn)
		if err != nil {
			return err
		}
		for _, stmt := range []string{
			`DELETE FROM gallery_entries`,
			`DELETE FROM gallery_filter_options`,
			`DELETE FROM thumbnail_jobs`,
			`DELETE FROM r2_sync_state`,
		} {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return invalidateGalleryQueryCachesOnConn(ctx, conn)
	}, db.WithMetricName("delete_all_gallery_images"))
	if err != nil {
		return 0, 0, err
	}
	s.InvalidateLocalCaches()

	allFNs := make(map[string]bool, len(referenced)+len(diskFilenames))
	for fn := range referenced {
		allFNs[fn] = true
	}
	for fn := range diskFilenames {
		allFNs[fn] = true
	}
	deletedFiles := 0
	// Re-check DB references in ONE chunked query instead of one pool
	// round-trip per file: the table was just emptied, so this only guards
	// against another worker re-referencing a file concurrently.
	fnList := make([]string, 0, len(allFNs))
	for fn := range allFNs {
		fnList = append(fnList, fn)
	}
	stillReferenced := make(map[string]bool, len(fnList))
	refErr := s.db.Read(ctx, func(conn *sql.Conn) error {
		for _, chunk := range db.IterSQLiteInChunks(fnList, db.DefaultInClauseChunkSize) {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, fn := range chunk {
				args[i] = fn
			}
			rows, err := conn.QueryContext(ctx, `SELECT DISTINCT filename FROM gallery_entries WHERE filename IN (`+placeholders+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var fn string
				if err := rows.Scan(&fn); err != nil {
					_ = rows.Close()
					return err
				}
				stillReferenced[fn] = true
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()
		}
		return nil
	})
	// A failed reference check must never delete a possibly referenced file.
	if refErr != nil {
		return total, deletedFiles, nil
	}
	for _, fn := range fnList {
		if stillReferenced[fn] {
			continue
		}
		if imgPath, ok := media.SafeImagePath(cfg.ImagesDir, fn); ok {
			if err := os.Remove(imgPath); err == nil {
				deletedFiles++
			}
		}
		thumbnails.DeleteThumbnailFile(cfg.ThumbnailsDir, fn)
	}
	return total, deletedFiles, nil
}

// GetGalleryCount returns total matching gallery entries.
func (s *Store) GetGalleryCount(ctx context.Context, filters *Filters) (int, error) {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	var count int
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`+whereSQL, params...).Scan(&count)
	}, db.WithMetricName("get_gallery_count"))
	return count, err
}

// GetGalleryIDs returns matching gallery entry IDs ordered newest first (sort_seq DESC, id DESC).
func (s *Store) GetGalleryIDs(ctx context.Context, filters *Filters) ([]string, error) {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	var ids []string
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		// db.Read may re-run this closure on SQLITE_BUSY: reset accumulated
		// state instead of appending duplicates.
		ids = ids[:0]
		rows, err := conn.QueryContext(ctx, `SELECT id FROM gallery_entries`+whereSQL+` ORDER BY sort_seq DESC, id DESC`, params...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}, db.WithMetricName("get_gallery_ids"))
	return ids, err
}

// IterGalleryExportRows streams export-shaped rows (newest-first) matching filters through callback fn.
func (s *Store) IterGalleryExportRows(ctx context.Context, filters *Filters, fn func(ExportRow) error) error {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	const batchSize = 500
	var lastSeq *int64
	var lastID *string

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var batch []ExportRow
		var nextSeq int64
		var nextID string
		err := s.db.Read(ctx, func(conn *sql.Conn) error {
			// db.Read may re-run this closure on SQLITE_BUSY: reset
			// accumulated state instead of appending duplicates.
			batch = batch[:0]
			curWhere := whereSQL
			curArgs := append([]any(nil), params...)
			if lastSeq != nil && lastID != nil {
				curWhere = combineWhere(whereSQL, "(sort_seq, id) < (?, ?)")
				curArgs = append(curArgs, *lastSeq, *lastID)
			}
			curArgs = append(curArgs, batchSize)
			rows, err := conn.QueryContext(
				ctx,
				`SELECT `+galleryColumnsSQL+` FROM gallery_entries`+curWhere+` ORDER BY sort_seq DESC, id DESC LIMIT ?`,
				curArgs...,
			)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			var (
				scan *galleryRowScanner
				dest []any
			)
			for rows.Next() {
				if scan == nil {
					scan = new(galleryRowScanner)
					dest = scan.bind()
				}
				if err := rows.Scan(dest...); err != nil {
					return err
				}
				r := scan.materialize()
				batch = append(batch, ExportRow{Entry: r.entry, SHA256: nullStrPtr(scan.sha256Val)})
				nextSeq = r.sortSeq
				nextID = r.entry.ID
			}
			return rows.Err()
		}, db.WithMetricName("iter_gallery_export_rows"))
		if err != nil {
			return err
		}
		for _, item := range batch {
			if err := fn(item); err != nil {
				return err
			}
		}
		if len(batch) < batchSize {
			break
		}
		sCopy := nextSeq
		idCopy := nextID
		lastSeq = &sCopy
		lastID = &idCopy
	}
	return nil
}

var (
	galleryInsertSQL          = buildGalleryInsertSQL()
	galleryUpsertSQL          = buildGalleryUpsertSQL()
	galleryUpsertReturningSQL = galleryUpsertSQL + " RETURNING " + galleryColumnsSQL

	allGalleryColumns = []string{
		"id", "prompt", "size", "filename", "thumbnail_filename", "created_at", "completed_at",
		"image_width", "image_height", "sent_prompt", "revised_prompt", "reported_size", "reported_quality",
		"upstream_duration_ms", "chroma_status", "diagnostics", "model", "quality", "output_format",
		"output_compression", "complexity", "frame_count", "frame_duration_ms", "markup_applied",
		"background", "response_format", "n", "api_path", "api_preset_name", "duration", "favorite",
		"bytes", "sha256", "sort_seq", "mask_coverage", "paste_back", "paste_back_scale", "safety_identifier",
	}
	intGalleryCols = map[string]bool{
		"image_width": true, "image_height": true, "upstream_duration_ms": true,
		"output_compression": true, "frame_count": true, "frame_duration_ms": true,
		"markup_applied": true, "n": true, "favorite": true, "bytes": true, "sort_seq": true,
	}
	realGalleryCols = map[string]bool{"mask_coverage": true, "paste_back_scale": true}
)

// buildGalleryInsertSQL renders the fixed gallery_entries insert-only statement
// once at init. Imports must never turn an ID collision into an update of a
// row another entry already owns (P0-1).
func buildGalleryInsertSQL() string {
	colsSQL := strings.Join(allGalleryColumns, ", ")
	phSQL := strings.Repeat("?,", len(allGalleryColumns)-1) + "?"
	return `INSERT INTO gallery_entries (` + colsSQL + `) VALUES (` + phSQL + `)`
}

// buildGalleryUpsertSQL renders the fixed gallery_entries upsert once at init
// instead of re-joining all 38 column names on every insert.
func buildGalleryUpsertSQL() string {
	updParts := make([]string, 0, len(allGalleryColumns)-1)
	for _, c := range allGalleryColumns {
		if c != "id" {
			updParts = append(updParts, c+" = excluded."+c)
		}
	}
	return buildGalleryInsertSQL() + " ON CONFLICT(id) DO UPDATE SET " + strings.Join(updParts, ", ")
}

func dedupeFilename(fn string, used map[string]bool, nextSuffix map[string]int) string {
	if !used[fn] {
		return fn
	}
	return nextDedupeCandidate(fn, used, nextSuffix)
}

// nextDedupeCandidate picks the next free `base_N.ext` candidate for an
// occupied name, continuing the counter dedupeFilename started for the same
// original name so suffixes stay consecutive across retries.
func nextDedupeCandidate(fn string, used map[string]bool, nextSuffix map[string]int) string {
	ext := filepath.Ext(fn)
	base := strings.TrimSuffix(fn, ext)
	key := base + "\x00" + ext
	counter := max(1, nextSuffix[key])
	for {
		cand := fmt.Sprintf("%s_%d%s", base, counter, ext)
		if !used[cand] {
			nextSuffix[key] = counter + 1
			return cand
		}
		counter++
	}
}

// publishFileNoReplace promotes a staged temp file to dest without ever
// replacing an existing file: same-directory hard links are atomic, and a
// create-only copy covers filesystems that refuse links. os.ErrExist means
// dest is occupied and the caller must retry with a different name.
func publishFileNoReplace(tmpPath, dest string) error {
	linkErr := os.Link(tmpPath, dest)
	if linkErr == nil {
		_ = os.Remove(tmpPath)
		return nil
	}
	if errors.Is(linkErr, os.ErrExist) {
		return linkErr
	}
	// Link support can be missing on exotic filesystems; the create-only copy
	// is equally atomic via O_EXCL. Genuine failures (ENOSPC, EACCES, ...)
	// resurface through the copy error.
	if copyErr := copyFileNoReplace(tmpPath, dest); copyErr != nil {
		return errors.Join(linkErr, copyErr)
	}
	_ = os.Remove(tmpPath)
	return nil
}

func copyFileNoReplace(tmpPath, dest string) error {
	src, err := os.Open(tmpPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(dest)
		return err
	}
	return dst.Close()
}

// ImportStagingDirName is the ImagesDir subdirectory where archive members are staged before
// being published into place, so an interrupted import never leaves files in the gallery itself.
const ImportStagingDirName = ".import-staging"

// StaleImportStagingTTL bounds how long a staged member may survive without an import job.
const StaleImportStagingTTL = 6 * time.Hour

// ImportStagingDir returns the directory shared by import jobs for one data directory.
func ImportStagingDir(cfg *config.Config) string {
	return filepath.Join(cfg.ImagesDir, ImportStagingDirName)
}

// SweepStaleImportStaging removes members staged by an import that never completed and
// returns how many files it deleted.
func SweepStaleImportStaging(cfg *config.Config, now time.Time) int {
	dir := ImportStagingDir(cfg)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil || now.Sub(info.ModTime()) < StaleImportStagingTTL {
			continue
		}
		if os.Remove(filepath.Join(dir, entry.Name())) == nil {
			removed++
		}
	}
	return removed
}

// StageImportRecord writes one already validated archive image into a temporary file in the
// import staging directory and returns the record an import batch consumes. Callers must keep
// the returned TempPath alive until ImportGalleryEntries runs and call CleanupImportRecords on
// failure, so an import never holds whole archives in memory.
func StageImportRecord(cfg *config.Config, sourceID string, entry map[string]any, filename string, imgBytes []byte, width, height int) (ImportRecord, error) {
	target, ok := media.SafeImagePath(cfg.ImagesDir, filename)
	if !ok {
		return ImportRecord{}, fmt.Errorf("invalid image filename: %s", filename)
	}
	stagingDir := ImportStagingDir(cfg)
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return ImportRecord{}, err
	}
	ext := filepath.Ext(target)
	stem := strings.TrimSuffix(filepath.Base(target), ext)
	f, err := os.CreateTemp(stagingDir, "."+stem+"-*"+ext+".tmp")
	if err != nil {
		return ImportRecord{}, err
	}
	tmpName := f.Name()
	hasher := sha256.New()
	if _, err := f.Write(imgBytes); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpName)
		return ImportRecord{}, err
	}
	hasher.Write(imgBytes)
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpName)
		return ImportRecord{}, err
	}
	return ImportRecord{
		SourceID: sourceID,
		Entry:    entry,
		TempPath: tmpName,
		Bytes:    int64(len(imgBytes)),
		SHA256:   hex.EncodeToString(hasher.Sum(nil)),
		Width:    width,
		Height:   height,
	}, nil
}

// CleanupImportRecords removes every staged temp file the import batch did not consume.
func CleanupImportRecords(records []ImportRecord) {
	for _, rec := range records {
		if rec.TempPath != "" {
			_ = os.Remove(rec.TempPath)
		}
	}
}

func writeTempImageFile(cfg *config.Config, imgBytes []byte, filename string) (tmpPath, destPath string, err error) {
	target, ok := media.SafeImagePathForConfig(cfg, filename)
	if !ok {
		return "", "", fmt.Errorf("invalid image filename: %s", filename)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", "", err
	}
	ext := filepath.Ext(target)
	stem := strings.TrimSuffix(filepath.Base(target), ext)
	f, err := os.CreateTemp(filepath.Dir(target), "."+stem+"-*"+ext+".tmp")
	if err != nil {
		return "", "", err
	}
	tmpName := f.Name()
	if _, err := f.Write(imgBytes); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpName)
		return "", "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", "", err
	}
	return tmpName, target, nil
}

// ImportGalleryEntries writes validated archive records to disk and SQLite in batches of 50,
// updating imageIDMap with old->new gallery entry IDs for collection restoration.
func (s *Store) ImportGalleryEntries(ctx context.Context, records []ImportRecord, imageIDMap map[string]string) (int, error) {
	totalImported := 0
	for start := 0; start < len(records); start += importBatchSize {
		end := min(len(records), start+importBatchSize)
		n, err := s.importGalleryBatch(ctx, records[start:end], imageIDMap)
		if err != nil {
			return totalImported, err
		}
		totalImported += n
	}
	return totalImported, nil
}

func (s *Store) importGalleryBatch(ctx context.Context, batch []ImportRecord, imageIDMap map[string]string) (int, error) {
	if len(batch) == 0 {
		return 0, nil
	}
	cfg := s.db.Config()
	type preparedItem struct {
		sourceID string
		entry    map[string]any
		tmpPath  string
		filename string
		// origName is the staged name before batch dedupe; suffix retries
		// must keep keying their counter off it to stay consecutive.
		origName string
	}
	var items []preparedItem
	cleanup := func() {
		for _, it := range items {
			if it.tmpPath != "" {
				_ = os.Remove(it.tmpPath)
			}
		}
	}

	nowStr := utils.UTCNow(time.Now().UTC())
	for recIdx, rec := range batch {
		if rec.Entry == nil {
			continue
		}
		idVal := strings.TrimSpace(fmt.Sprint(rec.Entry["id"]))
		fnVal := strings.TrimSpace(fmt.Sprint(rec.Entry["filename"]))
		if idVal == "" || idVal == "<nil>" || fnVal == "" || fnVal == "<nil>" {
			continue
		}
		norm := make(map[string]any, len(rec.Entry)+4)
		for k, v := range rec.Entry {
			norm[k] = v
		}
		norm["id"] = idVal
		norm["filename"] = fnVal
		if _, ok := norm["prompt"]; !ok || norm["prompt"] == nil {
			norm["prompt"] = ""
		}
		if _, ok := norm["size"]; !ok || norm["size"] == nil {
			norm["size"] = ""
		}
		if ca, _ := norm["created_at"].(string); ca == "" {
			norm["created_at"] = nowStr
		}
		if rec.TempPath == "" {
			cleanup()
			return 0, fmt.Errorf("import record %q has no staged image", fnVal)
		}
		norm["bytes"] = rec.Bytes
		norm["sha256"] = rec.SHA256
		delete(norm, "thumbnail_filename")

		if rec.Width > 0 && rec.Height > 0 && norm["image_width"] == nil {
			norm["image_width"] = rec.Width
			norm["image_height"] = rec.Height
		}
		items = append(items, preparedItem{
			sourceID: rec.SourceID,
			entry:    norm,
			tmpPath:  rec.TempPath,
			filename: fnVal,
			origName: fnVal,
		})
		batch[recIdx].TempPath = "" // staged file ownership moved into items
	}
	if len(items) == 0 {
		return 0, nil
	}

	// Dedupe incoming IDs and filenames against existing gallery_entries on a
	// read connection BEFORE opening the write transaction, so the file
	// renames below never run while holding the process-wide write lock.
	usedIDs := make(map[string]bool)
	usedFNs := make(map[string]bool)
	if readErr := s.db.Read(ctx, func(conn *sql.Conn) error {
		var anyRow int
		hasRows := conn.QueryRowContext(ctx, `SELECT 1 FROM gallery_entries LIMIT 1`).Scan(&anyRow) == nil
		if !hasRows {
			return nil
		}
		inIDs := make([]string, len(items))
		inFNs := make([]string, len(items))
		for i, it := range items {
			inIDs[i] = fmt.Sprint(it.entry["id"])
			inFNs[i] = it.filename
		}
		for _, chunk := range db.IterSQLiteInChunks(inFNs, db.DefaultInClauseChunkSize) {
			ph := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, c := range chunk {
				args[i] = c
			}
			rows, err := conn.QueryContext(ctx, `SELECT DISTINCT filename FROM gallery_entries WHERE filename IN (`+ph+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var fn string
				if err := rows.Scan(&fn); err != nil {
					_ = rows.Close()
					return err
				}
				usedFNs[fn] = true
			}
			_ = rows.Close()
		}
		for _, chunk := range db.IterSQLiteInChunks(inIDs, db.DefaultInClauseChunkSize) {
			ph := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, c := range chunk {
				args[i] = c
			}
			rows, err := conn.QueryContext(ctx, `SELECT id FROM gallery_entries WHERE id IN (`+ph+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return err
				}
				usedIDs[id] = true
			}
			_ = rows.Close()
		}
		return nil
	}); readErr != nil {
		cleanup()
		return 0, readErr
	}

	nextSuffix := make(map[string]int)
	for i := range items {
		id := fmt.Sprint(items[i].entry["id"])
		for usedIDs[id] {
			id = newUUIDv4()
		}
		items[i].entry["id"] = id
		usedIDs[id] = true

		fn := dedupeFilename(items[i].filename, usedFNs, nextSuffix)
		items[i].entry["filename"] = fn
		items[i].filename = fn
		usedFNs[fn] = true
	}

	// Promote temp files onto target filenames outside the write transaction:
	// publish latency (significant on NFS/network volumes) must not hold the
	// single write lock. Publication never replaces an existing file (P0-1):
	// an occupied name keeps its original bytes and the import retries with
	// the next free suffix, covering history rows, other batch members and
	// concurrent publishers. If the transaction below fails, published files
	// become orphans that CleanupOrphanGalleryFiles reclaims by TTL.
	for i := range items {
		dest, ok := media.SafeImagePath(cfg.ImagesDir, items[i].filename)
		if !ok {
			cleanup()
			return 0, fmt.Errorf("invalid destination filename %s", items[i].filename)
		}
		for {
			perr := publishFileNoReplace(items[i].tmpPath, dest)
			if perr == nil {
				break
			}
			if !errors.Is(perr, os.ErrExist) {
				cleanup()
				return 0, perr
			}
			next := nextDedupeCandidate(items[i].origName, usedFNs, nextSuffix)
			usedFNs[next] = true
			items[i].filename = next
			items[i].entry["filename"] = next
			dest, ok = media.SafeImagePath(cfg.ImagesDir, next)
			if !ok {
				cleanup()
				return 0, fmt.Errorf("invalid destination filename %s", next)
			}
		}
	}
	for i := range items {
		items[i].tmpPath = "" // ownership transferred to dest
	}
	// Verify the promoted files on disk here as well: the per-file stats must
	// not run inside the write transaction.
	enqueueNames := make([]string, 0, len(items))
	for _, it := range items {
		enqueueNames = append(enqueueNames, it.filename)
	}
	enqueueCandidates := thumbnails.FilterExistingImageFiles(cfg.ImagesDir, enqueueNames)

	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		// Insert gallery_entries rows
		var maxSeq int64
		_ = conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_seq), 0) FROM gallery_entries`).Scan(&maxSeq)
		nextSeq := maxSeq + 1

		stmt, perr := conn.PrepareContext(ctx, galleryInsertSQL)
		if perr != nil {
			return perr
		}
		defer func() { _ = stmt.Close() }()

		deltas := make(map[filterOptionKey]int)
		fNames := make([]string, 0, len(items))
		for _, it := range items {
			if it.entry["sort_seq"] == nil {
				it.entry["sort_seq"] = nextSeq
				nextSeq++
			}
			// Imports are insert-only: an ID occupied between the pre-batch
			// read and this serialized transaction gets a fresh UUID instead
			// of silently replacing another entry's row.
			for {
				var exists int
				qerr := conn.QueryRowContext(ctx, `SELECT 1 FROM gallery_entries WHERE id = ?`, fmt.Sprint(it.entry["id"])).Scan(&exists)
				if errors.Is(qerr, sql.ErrNoRows) {
					break
				}
				if qerr != nil {
					return qerr
				}
				it.entry["id"] = newUUIDv4()
			}
			vals := make([]any, len(allGalleryColumns))
			for idx, col := range allGalleryColumns {
				vals[idx] = coerceGalleryColVal(col, it.entry[col])
			}
			if _, err := stmt.ExecContext(ctx, vals...); err != nil {
				return err
			}
			addFilterOptionMapDeltas(deltas, it.entry, 1)
			fNames = append(fNames, it.filename)
		}
		if err := thumbnails.EnqueuePreparedOnConn(ctx, conn, enqueueCandidates, time.Now().UTC()); err != nil {
			return err
		}
		if err := applyFilterOptionDeltasOnConn(ctx, conn, deltas); err != nil {
			return err
		}
		if len(items) >= 100 && s.db.FTSAvailable() {
			_, _ = conn.ExecContext(ctx, `INSERT INTO gallery_entries_fts(gallery_entries_fts, rank) VALUES('merge', 16)`)
		}
		return invalidateGalleryQueryCachesOnConn(ctx, conn)
	}, db.WithMetricName("import_gallery_entries_batch"))
	if err != nil {
		cleanup()
		return 0, err
	}
	s.InvalidateLocalCaches()
	if imageIDMap != nil {
		for _, it := range items {
			if it.sourceID != "" {
				if _, exists := imageIDMap[it.sourceID]; !exists {
					imageIDMap[it.sourceID] = fmt.Sprint(it.entry["id"])
				}
			}
		}
	}
	return len(items), nil
}

func coerceGalleryColVal(col string, val any) any {
	if val == nil {
		if col == "favorite" {
			return 0
		}
		return nil
	}
	if col == "favorite" || col == "markup_applied" {
		switch b := val.(type) {
		case bool:
			if b {
				return 1
			}
			return 0
		case int:
			if b != 0 {
				return 1
			}
			return 0
		case float64:
			if b != 0 {
				return 1
			}
			return 0
		case json.Number:
			if i, err := b.Int64(); err == nil && i != 0 {
				return 1
			}
			return 0
		}
	}
	if col == "diagnostics" {
		switch d := val.(type) {
		case string:
			return d
		default:
			if b, err := json.Marshal(d); err == nil {
				return string(b)
			}
			return nil
		}
	}
	if intGalleryCols[col] {
		switch n := val.(type) {
		case int:
			return n
		case int64:
			return n
		case float64:
			return int64(n)
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i
			}
			return nil
		}
	}
	if realGalleryCols[col] {
		switch n := val.(type) {
		case float64:
			return n
		case json.Number:
			if f, err := n.Float64(); err == nil {
				return f
			}
			return nil
		}
	}
	return fmt.Sprint(val)
}

// AddToGallery persists imageBytes to ImagesDir and upserts the deterministic gallery row + thumbnail enqueue.
func (s *Store) AddToGallery(
	ctx context.Context,
	imageBytes []byte,
	imageID, prompt, size, filename string,
	metadata map[string]any,
) (*galleryschema.GalleryEntry, error) {
	return s.AddValidatedToGallery(ctx, imageBytes, imageID, prompt, size, filename, "", 0, 0, metadata)
}

// AddValidatedToGallery persists already-decoded/probed imageBytes to ImagesDir without
// re-decoding pixels when knownFormat, knownWidth, and knownHeight are provided.
func (s *Store) AddValidatedToGallery(
	ctx context.Context,
	imageBytes []byte,
	imageID, prompt, size, filename, knownFormat string,
	knownWidth, knownHeight int,
	metadata map[string]any,
) (*galleryschema.GalleryEntry, error) {
	cfg := s.db.Config()
	if cfg == nil {
		return nil, fmt.Errorf("missing config")
	}
	if strings.TrimSpace(imageID) == "" {
		imageID = newUUIDv4()
	}

	maxSVGBytes := max(1, cfg.MaxFileSizeMB) * 1024 * 1024
	maxPixels := int64(cfg.MaxImagePixels)
	if maxPixels <= 0 {
		maxPixels = 100_000_000
	}
	var (
		outFmt string
		w, h   int
		err    error
	)
	if knownFormat != "" && knownWidth > 0 && knownHeight > 0 {
		if _, herr := imaging.ValidateGeneratedImageHeaderBytes(imageBytes, filename, "", maxSVGBytes, maxPixels); herr != nil {
			return nil, herr
		}
		outFmt, w, h = knownFormat, knownWidth, knownHeight
	} else {
		outFmt, w, h, err = imaging.ImageDimensionMetadata(imageBytes, filename, maxSVGBytes, maxPixels)
		if err != nil {
			return nil, err
		}
	}

	tmpPath, dest, err := writeTempImageFile(cfg, imageBytes, filename)
	if err != nil {
		return nil, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp && tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	nowStr := utils.UTCNow(time.Now().UTC())
	sum := sha256.Sum256(imageBytes)
	entryMap := map[string]any{
		"id":         imageID,
		"prompt":     prompt,
		"size":       size,
		"filename":   filename,
		"created_at": nowStr,
		"bytes":      len(imageBytes),
		"sha256":     hex.EncodeToString(sum[:]),
	}
	for k, v := range metadata {
		if k == "id" || k == "prompt" || k == "size" || k == "filename" || k == "created_at" || v == nil {
			continue
		}
		entryMap[k] = v
	}
	if w > 0 && h > 0 {
		entryMap["image_width"] = w
		entryMap["image_height"] = h
	}
	if outFmt != "" {
		entryMap["output_format"] = outFmt
	}

	var (
		insertedRow galleryRow
		thumbMap    map[string]string
	)
	// Promote the staged file before opening the write transaction: rename
	// latency (significant on NFS/network volumes) must not hold the single
	// write lock. If the transaction below fails, the promoted file becomes an
	// orphan that CleanupOrphanGalleryFiles reclaims by TTL.
	if err := os.Rename(tmpPath, dest); err != nil {
		return nil, err
	}
	tmpPath = ""
	cleanupTmp = false
	// Verify the promoted file here: the per-file stat must not run inside
	// the write transaction.
	enqueueCandidates := thumbnails.FilterExistingImageFiles(cfg.ImagesDir, []string{filename})

	err = s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var txErr error
		insertedRow, thumbMap, txErr = s.publishValidatedEntryOnConn(ctx, conn, entryMap, enqueueCandidates)
		return txErr
	}, db.WithMetricName("insert_gallery_image"))
	if err != nil {
		return nil, err
	}
	hydrateEntry(cfg, &insertedRow.entry, thumbMap, time.Now().UTC())
	s.InvalidateLocalCaches()
	return &insertedRow.entry, nil
}

// AddValidatedToGalleryFenced publishes one settled gallery image inside the
// image unit's final commit: fence runs on the same write transaction
// connection as the gallery insert (and the image unit terminal write when a
// caller composes one), so a worker that lost its claim or whose parent job
// was cancelled can never land an image reference. It reuses the staging and
// conn-scoped publish of AddValidatedToGallery. fence may be nil for callers
// without a unit claim.
func (s *Store) AddValidatedToGalleryFenced(
	ctx context.Context,
	fence func(ctx context.Context, conn *sql.Conn) error,
	imageBytes []byte,
	imageID, prompt, size, filename, knownFormat string,
	knownWidth, knownHeight int,
	metadata map[string]any,
) (*galleryschema.GalleryEntry, error) {
	cfg := s.db.Config()
	if cfg == nil {
		return nil, fmt.Errorf("missing config")
	}
	if strings.TrimSpace(imageID) == "" {
		imageID = newUUIDv4()
	}

	maxSVGBytes := max(1, cfg.MaxFileSizeMB) * 1024 * 1024
	maxPixels := int64(cfg.MaxImagePixels)
	if maxPixels <= 0 {
		maxPixels = 100_000_000
	}
	var (
		outFmt string
		w, h   int
		err    error
	)
	if knownFormat != "" && knownWidth > 0 && knownHeight > 0 {
		if _, herr := imaging.ValidateGeneratedImageHeaderBytes(imageBytes, filename, "", maxSVGBytes, maxPixels); herr != nil {
			return nil, herr
		}
		outFmt, w, h = knownFormat, knownWidth, knownHeight
	} else {
		outFmt, w, h, err = imaging.ImageDimensionMetadata(imageBytes, filename, maxSVGBytes, maxPixels)
		if err != nil {
			return nil, err
		}
	}

	tmpPath, dest, err := writeTempImageFile(cfg, imageBytes, filename)
	if err != nil {
		return nil, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp && tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	nowStr := utils.UTCNow(time.Now().UTC())
	sum := sha256.Sum256(imageBytes)
	entryMap := map[string]any{
		"id":         imageID,
		"prompt":     prompt,
		"size":       size,
		"filename":   filename,
		"created_at": nowStr,
		"bytes":      len(imageBytes),
		"sha256":     hex.EncodeToString(sum[:]),
	}
	for k, v := range metadata {
		if k == "id" || k == "prompt" || k == "size" || k == "filename" || k == "created_at" || v == nil {
			continue
		}
		entryMap[k] = v
	}
	if w > 0 && h > 0 {
		entryMap["image_width"] = w
		entryMap["image_height"] = h
	}
	if outFmt != "" {
		entryMap["output_format"] = outFmt
	}

	var (
		insertedRow galleryRow
		thumbMap    map[string]string
	)
	// Promote the staged file before opening the write transaction: rename
	// latency (significant on NFS/network volumes) must not hold the single
	// write lock. If the transaction below fails, the promoted file becomes an
	// orphan that CleanupOrphanGalleryFiles reclaims by TTL.
	if err := os.Rename(tmpPath, dest); err != nil {
		return nil, err
	}
	tmpPath = ""
	cleanupTmp = false

	// Verify the promoted file here: the per-file stat must not run inside
	// the write transaction.
	enqueueCandidates := thumbnails.FilterExistingImageFiles(cfg.ImagesDir, []string{filename})

	err = s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if fence != nil {
			if ferr := fence(ctx, conn); ferr != nil {
				return ferr
			}
		}
		var terr error
		insertedRow, thumbMap, terr = s.publishValidatedEntryOnConn(ctx, conn, entryMap, enqueueCandidates)
		return terr
	}, db.WithMetricName("insert_gallery_image_fenced"))
	if err != nil {
		return nil, err
	}
	hydrateEntry(cfg, &insertedRow.entry, thumbMap, time.Now().UTC())
	return &insertedRow.entry, nil
}

// publishValidatedEntryOnConn inserts one validated gallery entry on the
// caller's connection: sort_seq assignment, the upsert, thumbnail enqueue,
// filter-option deltas and the gallery version bump. It also returns the
// thumbnail status projection for hydrating the returned entry (a per-file
// stat on the transaction connection, matching the read path AddValidatedToGallery
// already paid for). AddValidatedToGallery runs it inside its own write
// transaction; the fenced image unit commit (P1-1) runs it on the same
// connection as the unit terminal write so an image reference and the unit
// result commit atomically. entryMap must carry the gallery column keys;
// sort_seq is assigned here when absent.
func (s *Store) publishValidatedEntryOnConn(ctx context.Context, conn *sql.Conn, entryMap map[string]any, enqueueCandidates []string) (galleryRow, map[string]string, error) {
	imageID, _ := entryMap["id"].(string)
	var prevSeq sql.NullInt64
	var prevModel, prevPreset, prevSize sql.NullString
	existed := conn.QueryRowContext(
		ctx,
		`SELECT sort_seq, model, api_preset_name, size FROM gallery_entries WHERE id = ?`,
		imageID,
	).Scan(&prevSeq, &prevModel, &prevPreset, &prevSize) == nil

	if existed && prevSeq.Valid {
		entryMap["sort_seq"] = prevSeq.Int64
	} else {
		var maxSeq int64
		_ = conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_seq), 0) FROM gallery_entries`).Scan(&maxSeq)
		entryMap["sort_seq"] = maxSeq + 1
	}

	vals := make([]any, len(allGalleryColumns))
	for idx, col := range allGalleryColumns {
		vals[idx] = coerceGalleryColVal(col, entryMap[col])
	}
	r, err := scanGalleryRow(conn.QueryRowContext(ctx, galleryUpsertReturningSQL, vals...))
	if err != nil {
		return galleryRow{}, nil, err
	}
	if err := thumbnails.EnqueuePreparedOnConn(ctx, conn, enqueueCandidates, time.Now().UTC()); err != nil {
		return galleryRow{}, nil, err
	}

	deltas := make(map[filterOptionKey]int)
	if existed {
		addFilterOptionDeltas(deltas, prevModel, prevPreset, prevSize, -1)
	}
	addFilterOptionMapDeltas(deltas, entryMap, 1)
	if err := applyFilterOptionDeltasOnConn(ctx, conn, deltas); err != nil {
		return galleryRow{}, nil, err
	}
	// New images land at sort_seq = max+1 on top: existing anchors stay
	// valid, so only bump the version instead of wiping the table.
	if err := bumpGalleryVersionOnConn(ctx, conn); err != nil {
		return galleryRow{}, nil, err
	}
	thumbMap, err := s.getThumbnailStatusMapOnConn(ctx, conn, []galleryRow{r})
	if err != nil {
		return galleryRow{}, nil, err
	}
	return r, thumbMap, nil
}

// UpdateGalleryEntry updates permitted non-nil metadata columns on an existing gallery entry.
func (s *Store) UpdateGalleryEntry(ctx context.Context, imageID string, updates map[string]any) (*galleryschema.GalleryEntry, error) {
	cfg := s.db.Config()
	allowed := make(map[string]any)
	allowedCols := make(map[string]bool, len(allGalleryColumns))
	for _, c := range allGalleryColumns {
		allowedCols[c] = true
	}
	var keys []string
	for k, v := range updates {
		if k != "id" && allowedCols[k] && v != nil {
			allowed[k] = coerceGalleryColVal(k, v)
			keys = append(keys, k)
		}
	}
	var out *galleryschema.GalleryEntry
	var thumbStatus map[string]string
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `SELECT `+galleryColumnsSQL+` FROM gallery_entries WHERE id = ?`, imageID)
		cur, err := scanGalleryRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			prevModel := toNullString(cur.entry.Model)
			prevPreset := toNullString(cur.entry.APIPresetName)
			prevSize := sql.NullString{String: cur.entry.Size, Valid: cur.entry.Size != ""}

			assigns := make([]string, len(keys))
			args := make([]any, 0, len(keys)+1)
			for i, k := range keys {
				assigns[i] = k + " = ?"
				args = append(args, allowed[k])
			}
			args = append(args, imageID)
			uRow := conn.QueryRowContext(
				ctx,
				`UPDATE gallery_entries SET `+strings.Join(assigns, ", ")+` WHERE id = ? RETURNING `+galleryColumnsSQL,
				args...,
			)
			cur, err = scanGalleryRow(uRow)
			if err != nil {
				return err
			}
			invalidateAnchors := false
			for _, k := range keys {
				switch k {
				case "prompt", "model", "api_preset_name", "size", "favorite", "created_at", "sort_seq", "bytes", "filename":
					invalidateAnchors = true
				}
			}
			if invalidateAnchors {
				if err := invalidateGalleryQueryCachesOnConn(ctx, conn); err != nil {
					return err
				}
			}
			if allowed["model"] != nil || allowed["api_preset_name"] != nil || allowed["size"] != nil {
				deltas := make(map[filterOptionKey]int)
				addFilterOptionDeltas(deltas, prevModel, prevPreset, prevSize, -1)
				addFilterOptionDeltas(deltas, toNullString(cur.entry.Model), toNullString(cur.entry.APIPresetName), sql.NullString{String: cur.entry.Size, Valid: cur.entry.Size != ""}, 1)
				if err := applyFilterOptionDeltasOnConn(ctx, conn, deltas); err != nil {
					return err
				}
			}
		}
		thumbMap, err := s.getThumbnailStatusMapOnConn(ctx, conn, []galleryRow{cur})
		if err != nil {
			return err
		}
		// Hydration stats the thumbnail files; keep that filesystem work out
		// of the write transaction (AddValidatedToGallery is the reference).
		thumbStatus = thumbMap
		out = &cur.entry
		return nil
	}, db.WithMetricName("update_gallery_entry"))
	if err != nil {
		return nil, err
	}
	if out != nil {
		hydrateEntry(cfg, out, thumbStatus, time.Now().UTC())
	}
	if len(keys) > 0 {
		s.InvalidateLocalCaches()
	}
	return out, nil
}

func toNullString(p *string) sql.NullString {
	if p == nil || *p == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: *p, Valid: true}
}
