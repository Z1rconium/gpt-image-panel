package gallery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

var (
	// ErrCollectionNameConflict indicates a case-insensitive duplicate collection name.
	ErrCollectionNameConflict = errors.New("A collection with this name already exists")
	// ErrCollectionAliasConflict indicates a case-insensitive duplicate collection asset alias.
	ErrCollectionAliasConflict = errors.New("A collection with this asset alias already exists")
)

// collectionSelectSQL lists collections with their image count and cover.
// The cover is resolved once per collection through a LEFT JOIN whose ON
// clause holds the correlated "top item by sort_seq/id" subquery; cover.id
// and cover.filename are then read off the joined row. This replaces the
// previous shape that ran the identical correlated subquery twice (once for
// cover_image_id, once for cover_filename). The image count stays an
// independent subquery. An empty collection yields NULL cover columns via
// the LEFT JOIN, preserving the previous NULL cover semantics.
const collectionSelectSQL = `
	SELECT
		c.id,
		c.name,
		c.asset_alias,
		c.position,
		c.is_default,
		c.created_at,
		c.updated_at,
		(
			SELECT COUNT(*)
			FROM gallery_collection_items AS items
			WHERE items.collection_id = c.id
		) AS image_count,
		cover.id AS cover_image_id,
		cover.filename AS cover_filename
	FROM gallery_collections AS c
	LEFT JOIN gallery_entries AS cover ON cover.id = (
		SELECT e.id
		FROM gallery_collection_items AS items
		JOIN gallery_entries AS e ON e.id = items.image_id
		WHERE items.collection_id = c.id
		ORDER BY e.sort_seq DESC, e.id DESC
		LIMIT 1
	)
`

func scanCollection(scanner interface{ Scan(...any) error }) (galleryschema.GalleryCollection, error) {
	var c galleryschema.GalleryCollection
	var assetAlias, coverImageID, coverFilename sql.NullString
	var position, isDefault, imageCount sql.NullInt64

	err := scanner.Scan(
		&c.ID,
		&c.Name,
		&assetAlias,
		&position,
		&isDefault,
		&c.CreatedAt,
		&c.UpdatedAt,
		&imageCount,
		&coverImageID,
		&coverFilename,
	)
	if err != nil {
		return galleryschema.GalleryCollection{}, err
	}
	c.AssetAlias = nullStrPtr(assetAlias)
	c.Position = int(position.Int64)
	c.IsDefault = isDefault.Int64 != 0
	c.ImageCount = int(imageCount.Int64)
	c.CoverImageID = nullStrPtr(coverImageID)
	c.CoverFilename = nullStrPtr(coverFilename)
	return c, nil
}

// ListGalleryCollections returns all collections ordered by position ASC, created_at ASC, id ASC.
func (s *Store) ListGalleryCollections(ctx context.Context) ([]galleryschema.GalleryCollection, error) {
	out := []galleryschema.GalleryCollection{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			collectionSelectSQL+` ORDER BY c.position ASC, c.created_at ASC, c.id ASC`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			c, err := scanCollection(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	}, db.WithMetricName("list_gallery_collections"))
	return out, err
}

// GetGalleryCollection returns one collection by ID or (nil, nil) when missing.
func (s *Store) GetGalleryCollection(ctx context.Context, collectionID string) (*galleryschema.GalleryCollection, error) {
	var out *galleryschema.GalleryCollection
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, collectionSelectSQL+` WHERE c.id = ?`, collectionID)
		c, err := scanCollection(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &c
		return nil
	}, db.WithMetricName("get_gallery_collection"))
	return out, err
}

// IsSupportedReferenceFormat excludes SVG and GIF items from reference image lists.
func IsSupportedReferenceFormat(outputFormat *string, filename string) bool {
	if outputFormat != nil {
		fmt := strings.ToLower(strings.TrimSpace(*outputFormat))
		if fmt == "svg" || fmt == "gif" {
			return false
		}
	}
	name := strings.ToLower(strings.TrimSpace(filename))
	return !strings.HasSuffix(name, ".svg") && !strings.HasSuffix(name, ".gif")
}

// ListCollectionReferenceImageIDsOnConn returns ordered image IDs of supported raster references in collectionID.
func ListCollectionReferenceImageIDsOnConn(ctx context.Context, conn *sql.Conn, collectionID string) ([]string, error) {
	rows, err := conn.QueryContext(
		ctx,
		`SELECT e.id, e.output_format, e.filename
		 FROM gallery_collection_items AS i
		 JOIN gallery_entries AS e ON e.id = i.image_id
		 WHERE i.collection_id = ?
		 ORDER BY i.position IS NULL, i.position ASC, i.added_at ASC, i.image_id ASC`,
		collectionID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		var outFmt sql.NullString
		var filename string
		if err := rows.Scan(&id, &outFmt, &filename); err != nil {
			return nil, err
		}
		var fmtPtr *string
		if outFmt.Valid {
			v := outFmt.String
			fmtPtr = &v
		}
		if IsSupportedReferenceFormat(fmtPtr, filename) {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// ListCollectionReferenceEntries fetches ordered reference entries for collectionID,
// returning (nil, nil) when the collection does not exist.
func (s *Store) ListCollectionReferenceEntries(ctx context.Context, collectionID string) (*galleryschema.GalleryCollectionReferencesResponse, error) {
	var collection *galleryschema.GalleryCollection
	orderedIDs := []string{}

	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, collectionSelectSQL+` WHERE c.id = ?`, collectionID)
		c, err := scanCollection(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		collection = &c

		rows, err := conn.QueryContext(
			ctx,
			`SELECT items.image_id
			 FROM gallery_collection_items AS items
			 WHERE items.collection_id = ?
			 ORDER BY items.position IS NULL, items.position ASC, items.added_at ASC, items.image_id ASC`,
			collectionID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			orderedIDs = append(orderedIDs, id)
		}
		return rows.Err()
	}, db.WithMetricName("list_collection_reference_entries"))
	if err != nil || collection == nil {
		return nil, err
	}

	allEntries, err := s.GetGalleryEntriesByIDs(ctx, orderedIDs)
	if err != nil {
		return nil, err
	}
	validEntries := []galleryschema.GalleryEntry{}
	skipped := 0
	for _, entry := range allEntries {
		if IsSupportedReferenceFormat(entry.OutputFormat, entry.Filename) {
			validEntries = append(validEntries, entry)
		} else {
			skipped++
		}
	}

	return &galleryschema.GalleryCollectionReferencesResponse{
		Collection:         *collection,
		Images:             validEntries,
		ItemIDs:            orderedIDs,
		TotalCount:         len(orderedIDs),
		SkippedUnsupported: skipped,
	}, nil
}

// GetGalleryImageCollectionIDs returns ordered collection IDs containing imageID.
func (s *Store) GetGalleryImageCollectionIDs(ctx context.Context, imageID string) ([]string, error) {
	out := []string{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT items.collection_id
			 FROM gallery_collection_items AS items
			 JOIN gallery_collections AS c ON c.id = items.collection_id
			 WHERE items.image_id = ?
			 ORDER BY c.position ASC, c.created_at ASC`,
			imageID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				return err
			}
			out = append(out, cid)
		}
		return rows.Err()
	}, db.WithMetricName("get_gallery_image_collection_ids"))
	return out, err
}

func getCollectionOnConn(ctx context.Context, conn *sql.Conn, collectionID string) (*galleryschema.GalleryCollection, error) {
	row := conn.QueryRowContext(ctx, collectionSelectSQL+` WHERE c.id = ?`, collectionID)
	c, err := scanCollection(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func nameTakenOnConn(ctx context.Context, conn *sql.Conn, name, excludeID string) (bool, error) {
	// gallery_collections.name is declared COLLATE NOCASE, so this is a
	// case-insensitive equality probe served by the unique index on name —
	// no need to scan the whole table and EqualFold in Go.
	var existing string
	err := conn.QueryRowContext(ctx,
		`SELECT name FROM gallery_collections WHERE name = ? AND id != ? LIMIT 1`,
		name, excludeID).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func aliasTakenOnConn(ctx context.Context, conn *sql.Conn, alias, excludeID string) (bool, error) {
	rows, err := conn.QueryContext(ctx, `SELECT asset_alias FROM gallery_collections WHERE asset_alias IS NOT NULL AND id != ?`, excludeID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var existing string
		if err := rows.Scan(&existing); err != nil {
			return false, err
		}
		if strings.EqualFold(existing, alias) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// HasAssetCollections reports true when at least one collection configures a non-empty asset_alias.
func (s *Store) HasAssetCollections(ctx context.Context) (bool, error) {
	var has bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var one int
		err := conn.QueryRowContext(
			ctx,
			`SELECT 1 FROM gallery_collections WHERE asset_alias IS NOT NULL AND trim(asset_alias) != '' LIMIT 1`,
		).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		has = true
		return nil
	}, db.WithMetricName("has_asset_collections"))
	return has, err
}

// CreateGalleryCollection creates a new collection, returning ErrCollectionNameConflict or ErrCollectionAliasConflict on collisions.
func (s *Store) CreateGalleryCollection(ctx context.Context, name string, assetAlias *string) (*galleryschema.GalleryCollection, error) {
	nowStr := utils.UTCNow(time.Now().UTC())
	collectionID := utils.NewCorrelationID()
	var created *galleryschema.GalleryCollection
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if taken, err := nameTakenOnConn(ctx, conn, name, ""); err != nil {
			return err
		} else if taken {
			return ErrCollectionNameConflict
		}
		if assetAlias != nil {
			if taken, err := aliasTakenOnConn(ctx, conn, *assetAlias, ""); err != nil {
				return err
			} else if taken {
				return ErrCollectionAliasConflict
			}
		}
		var maxPos int
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), -1) FROM gallery_collections`).Scan(&maxPos); err != nil {
			return err
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO gallery_collections (id, name, asset_alias, position, is_default, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 0, ?, ?)`,
			collectionID, name, assetAlias, maxPos+1, nowStr, nowStr,
		); err != nil {
			return err
		}
		var err error
		created, err = getCollectionOnConn(ctx, conn, collectionID)
		return err
	}, db.WithMetricName("create_gallery_collection"))
	return created, err
}

// UpdateGalleryCollection updates name, is_default, and/or asset_alias (tri-state via assetAliasSet).
// Returns (nil, nil) when collectionID does not exist.
func (s *Store) UpdateGalleryCollection(
	ctx context.Context,
	collectionID string,
	name *string,
	isDefault *bool,
	assetAlias *string,
	assetAliasSet bool,
) (*galleryschema.GalleryCollection, error) {
	nowStr := utils.UTCNow(time.Now().UTC())
	var updated *galleryschema.GalleryCollection
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		existing, err := getCollectionOnConn(ctx, conn, collectionID)
		if err != nil || existing == nil {
			return err
		}
		if name != nil {
			if taken, err := nameTakenOnConn(ctx, conn, *name, collectionID); err != nil {
				return err
			} else if taken {
				return ErrCollectionNameConflict
			}
			if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET name = ?, updated_at = ? WHERE id = ?`, *name, nowStr, collectionID); err != nil {
				return err
			}
		}
		if assetAliasSet {
			if assetAlias != nil {
				if taken, err := aliasTakenOnConn(ctx, conn, *assetAlias, collectionID); err != nil {
					return err
				} else if taken {
					return ErrCollectionAliasConflict
				}
				if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET asset_alias = ?, updated_at = ? WHERE id = ?`, *assetAlias, nowStr, collectionID); err != nil {
					return err
				}
			} else {
				if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET asset_alias = NULL, updated_at = ? WHERE id = ?`, nowStr, collectionID); err != nil {
					return err
				}
			}
		}
		if isDefault != nil {
			if *isDefault {
				if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET is_default = 0, updated_at = ? WHERE is_default = 1 AND id != ?`, nowStr, collectionID); err != nil {
					return err
				}
				if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET is_default = 1, updated_at = ? WHERE id = ?`, nowStr, collectionID); err != nil {
					return err
				}
			} else {
				if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET is_default = 0, updated_at = ? WHERE id = ?`, nowStr, collectionID); err != nil {
					return err
				}
			}
		}
		updated, err = getCollectionOnConn(ctx, conn, collectionID)
		return err
	}, db.WithMetricName("update_gallery_collection"))
	return updated, err
}

// DeleteGalleryCollection deletes collectionID and invalidates gallery query caches if removed.
func (s *Store) DeleteGalleryCollection(ctx context.Context, collectionID string) (bool, error) {
	var deleted bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM gallery_collections WHERE id = ?`, collectionID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		deleted = n > 0
		if deleted {
			return invalidateGalleryQueryCachesOnConn(ctx, conn)
		}
		return nil
	}, db.WithMetricName("delete_gallery_collection"))
	if deleted {
		s.InvalidateLocalCaches()
	}
	return deleted, err
}

// ReorderGalleryCollections rewrites positions iff ids is an exact permutation of existing collection IDs.
func (s *Store) ReorderGalleryCollections(ctx context.Context, ids []string) ([]galleryschema.GalleryCollection, bool, error) {
	nowStr := utils.UTCNow(time.Now().UTC())
	valid := true
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `SELECT id FROM gallery_collections`)
		if err != nil {
			return err
		}
		existing := make(map[string]bool)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			existing[id] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if len(ids) != len(existing) {
			valid = false
			return nil
		}
		for _, id := range ids {
			if !existing[id] {
				valid = false
				return nil
			}
		}
		for pos, id := range ids {
			if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET position = ?, updated_at = ? WHERE id = ?`, pos, nowStr, id); err != nil {
				return err
			}
		}
		return nil
	}, db.WithMetricName("reorder_gallery_collections"))
	if err != nil || !valid {
		return nil, valid, err
	}
	list, err := s.ListGalleryCollections(ctx)
	return list, true, err
}

// ReorderGalleryCollectionItems rewrites member positions iff collection exists and ids is an exact permutation of members.
// Returns (collection, exists, validPermutation, error).
func (s *Store) ReorderGalleryCollectionItems(ctx context.Context, collectionID string, ids []string) (*galleryschema.GalleryCollection, bool, bool, error) {
	nowStr := utils.UTCNow(time.Now().UTC())
	var exists, validPerm bool
	var out *galleryschema.GalleryCollection
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		col, err := getCollectionOnConn(ctx, conn, collectionID)
		if err != nil || col == nil {
			return err
		}
		exists = true

		rows, err := conn.QueryContext(ctx, `SELECT image_id FROM gallery_collection_items WHERE collection_id = ?`, collectionID)
		if err != nil {
			return err
		}
		members := make(map[string]bool)
		for rows.Next() {
			var imgID string
			if err := rows.Scan(&imgID); err != nil {
				_ = rows.Close()
				return err
			}
			members[imgID] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if len(ids) != len(members) {
			return nil
		}
		for _, id := range ids {
			if !members[id] {
				return nil
			}
		}
		validPerm = true
		for pos, imgID := range ids {
			if _, err := conn.ExecContext(
				ctx,
				`UPDATE gallery_collection_items SET position = ? WHERE collection_id = ? AND image_id = ?`,
				pos, collectionID, imgID,
			); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE gallery_collections SET updated_at = ? WHERE id = ?`, nowStr, collectionID); err != nil {
			return err
		}
		out, err = getCollectionOnConn(ctx, conn, collectionID)
		return err
	}, db.WithMetricName("reorder_gallery_collection_items"))
	return out, exists, validPerm, err
}

// collectionOnConn loads one collection row on any connection; a missing
// collection yields (nil, nil).
func collectionOnConn(ctx context.Context, conn *sql.Conn, collectionID string) (*galleryschema.GalleryCollection, error) {
	row := conn.QueryRowContext(ctx, collectionSelectSQL+` WHERE c.id = ?`, collectionID)
	c, err := scanCollection(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// AddGalleryCollectionItems adds imageIDs into collectionID and invalidates gallery caches when changed.
func (s *Store) AddGalleryCollectionItems(ctx context.Context, collectionID string, imageIDs []string) (int, *galleryschema.GalleryCollection, error) {
	chunks := db.IterSQLiteInChunks(imageIDs, db.DefaultInClauseChunkSize)
	if len(chunks) == 0 {
		col, err := s.GetGalleryCollection(ctx, collectionID)
		return 0, col, err
	}
	nowStr := utils.UTCNow(time.Now().UTC())
	changed := 0
	var updated *galleryschema.GalleryCollection
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		existing, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		if existing == nil {
			return nil
		}
		for _, chunk := range chunks {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, 0, len(chunk)+2)
			args = append(args, collectionID, nowStr)
			for _, id := range chunk {
				args = append(args, id)
			}
			res, err := conn.ExecContext(
				ctx,
				`INSERT OR IGNORE INTO gallery_collection_items (collection_id, image_id, added_at)
				 SELECT ?, id, ? FROM gallery_entries WHERE id IN (`+placeholders+`)`,
				args...,
			)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				changed += int(n)
			}
		}
		if changed > 0 {
			if err := invalidateGalleryQueryCachesOnConn(ctx, conn); err != nil {
				return err
			}
		}
		cur, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		updated = cur
		return nil
	}, db.WithMetricName("add_gallery_collection_items"))
	if changed > 0 {
		s.InvalidateLocalCaches()
	}
	return changed, updated, err
}

// AddGalleryCollectionItemsByFilters adds all matching gallery entries into collectionID.
func (s *Store) AddGalleryCollectionItemsByFilters(ctx context.Context, collectionID string, filters *Filters) (int, *galleryschema.GalleryCollection, error) {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	nowStr := utils.UTCNow(time.Now().UTC())
	changed := 0
	var updated *galleryschema.GalleryCollection
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		existing, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		if existing == nil {
			return nil
		}
		args := make([]any, 0, len(params)+2)
		args = append(args, collectionID, nowStr)
		args = append(args, params...)
		res, err := conn.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO gallery_collection_items (collection_id, image_id, added_at)
			 SELECT ?, id, ? FROM gallery_entries`+whereSQL,
			args...,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = max(0, int(n))
		if changed > 0 {
			if err := invalidateGalleryQueryCachesOnConn(ctx, conn); err != nil {
				return err
			}
		}
		cur, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		updated = cur
		return nil
	}, db.WithMetricName("add_gallery_collection_items_by_filters"))
	if changed > 0 {
		s.InvalidateLocalCaches()
	}
	return changed, updated, err
}

// RemoveGalleryCollectionItems removes imageIDs from collectionID.
func (s *Store) RemoveGalleryCollectionItems(ctx context.Context, collectionID string, imageIDs []string) (int, *galleryschema.GalleryCollection, error) {
	chunks := db.IterSQLiteInChunks(imageIDs, db.DefaultInClauseChunkSize)
	if len(chunks) == 0 {
		col, err := s.GetGalleryCollection(ctx, collectionID)
		return 0, col, err
	}
	changed := 0
	var updated *galleryschema.GalleryCollection
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		existing, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		if existing == nil {
			return nil
		}
		for _, chunk := range chunks {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, 0, len(chunk)+1)
			args = append(args, collectionID)
			for _, id := range chunk {
				args = append(args, id)
			}
			res, err := conn.ExecContext(
				ctx,
				`DELETE FROM gallery_collection_items WHERE collection_id = ? AND image_id IN (`+placeholders+`)`,
				args...,
			)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				changed += int(n)
			}
		}
		if changed > 0 {
			if err := invalidateGalleryQueryCachesOnConn(ctx, conn); err != nil {
				return err
			}
		}
		cur, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		updated = cur
		return nil
	}, db.WithMetricName("remove_gallery_collection_items"))
	if changed > 0 {
		s.InvalidateLocalCaches()
	}
	return changed, updated, err
}

// RemoveGalleryCollectionItemsByFilters removes all matching gallery entries from collectionID.
func (s *Store) RemoveGalleryCollectionItemsByFilters(ctx context.Context, collectionID string, filters *Filters) (int, *galleryschema.GalleryCollection, error) {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	changed := 0
	var updated *galleryschema.GalleryCollection
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		existing, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		if existing == nil {
			return nil
		}
		args := make([]any, 0, len(params)+1)
		args = append(args, collectionID)
		args = append(args, params...)
		res, err := conn.ExecContext(
			ctx,
			`DELETE FROM gallery_collection_items WHERE collection_id = ? AND image_id IN (SELECT id FROM gallery_entries`+whereSQL+`)`,
			args...,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		changed = max(0, int(n))
		if changed > 0 {
			if err := invalidateGalleryQueryCachesOnConn(ctx, conn); err != nil {
				return err
			}
		}
		cur, cerr := collectionOnConn(ctx, conn, collectionID)
		if cerr != nil {
			return cerr
		}
		updated = cur
		return nil
	}, db.WithMetricName("remove_gallery_collection_items_by_filters"))
	if changed > 0 {
		s.InvalidateLocalCaches()
	}
	return changed, updated, err
}

// ExportedCollection represents one collection record inside an export archive's metadata.
type ExportedCollection struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	AssetAlias *string  `json:"asset_alias"`
	IsDefault  bool     `json:"is_default"`
	ImageIDs   []string `json:"image_ids"`
}

// ExportGalleryCollections snapshots collection metadata and ordered member IDs for archive export.
func (s *Store) ExportGalleryCollections(ctx context.Context) ([]ExportedCollection, error) {
	var cols []ExportedCollection
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `SELECT id, name, asset_alias, is_default FROM gallery_collections ORDER BY position, created_at, id`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var c ExportedCollection
			var alias sql.NullString
			var isDef int
			if err := rows.Scan(&c.ID, &c.Name, &alias, &isDef); err != nil {
				_ = rows.Close()
				return err
			}
			c.AssetAlias = nullStrPtr(alias)
			c.IsDefault = isDef != 0
			c.ImageIDs = []string{}
			cols = append(cols, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		byCol := make(map[string][]string, len(cols))
		mRows, err := conn.QueryContext(
			ctx,
			`SELECT collection_id, image_id FROM gallery_collection_items
			 ORDER BY collection_id, position IS NULL, position, added_at, image_id`,
		)
		if err != nil {
			return err
		}
		for mRows.Next() {
			var cid, imgID string
			if err := mRows.Scan(&cid, &imgID); err != nil {
				_ = mRows.Close()
				return err
			}
			byCol[cid] = append(byCol[cid], imgID)
		}
		if err := mRows.Err(); err != nil {
			_ = mRows.Close()
			return err
		}
		_ = mRows.Close()

		for i := range cols {
			if ids, ok := byCol[cols[i].ID]; ok {
				cols[i].ImageIDs = ids
			}
		}
		return nil
	}, db.WithMetricName("export_gallery_collections"))
	return cols, err
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// RestoreGalleryCollections imports archived collections without replacing existing ones,
// deduping conflicting names/aliases and remapping archived image IDs.
func (s *Store) RestoreGalleryCollections(ctx context.Context, collections []ExportedCollection, imageIDMap map[string]string) error {
	if len(collections) == 0 {
		return nil
	}
	nowStr := utils.UTCNow(time.Now().UTC())
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var position int
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), -1) + 1 FROM gallery_collections`).Scan(&position); err != nil {
			return err
		}
		rows, err := conn.QueryContext(ctx, `SELECT name, asset_alias FROM gallery_collections`)
		if err != nil {
			return err
		}
		names := make(map[string]bool)
		aliases := make(map[string]bool)
		for rows.Next() {
			var n string
			var a sql.NullString
			if err := rows.Scan(&n, &a); err != nil {
				_ = rows.Close()
				return err
			}
			names[strings.ToLower(n)] = true
			if a.Valid && a.String != "" {
				aliases[strings.ToLower(a.String)] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		var hasDefaultInt int
		err = conn.QueryRowContext(ctx, `SELECT 1 FROM gallery_collections WHERE is_default = 1 LIMIT 1`).Scan(&hasDefaultInt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		hasDefault := err == nil

		nextNameSuffix := make(map[string]int)
		nextAliasSuffix := make(map[string]int)

		for _, col := range collections {
			origName := col.Name
			name := origName
			nameKey := strings.ToLower(origName)
			if names[nameKey] {
				sufNum := max(1, nextNameSuffix[nameKey])
				for names[strings.ToLower(name)] {
					suffix := fmt.Sprintf(" (%d)", sufNum)
					name = strings.TrimSpace(truncateRunes(origName, 60-len([]rune(suffix)))) + suffix
					sufNum++
				}
				nextNameSuffix[nameKey] = sufNum
			}
			names[strings.ToLower(name)] = true

			var finalAlias *string
			if col.AssetAlias != nil && *col.AssetAlias != "" {
				origAlias := *col.AssetAlias
				alias := origAlias
				aliasKey := strings.ToLower(origAlias)
				if aliases[aliasKey] {
					sufNum := max(1, nextAliasSuffix[aliasKey])
					for aliases[strings.ToLower(alias)] {
						suffix := fmt.Sprintf("_%d", sufNum)
						alias = truncateRunes(origAlias, 32-len([]rune(suffix))) + suffix
						sufNum++
					}
					nextAliasSuffix[aliasKey] = sufNum
				}
				aliases[strings.ToLower(alias)] = true
				finalAlias = &alias
			}

			colID := utils.NewCorrelationID()
			isDef := col.IsDefault && !hasDefault
			hasDefault = hasDefault || isDef
			isDefInt := 0
			if isDef {
				isDefInt = 1
			}
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_collections (id, name, asset_alias, position, is_default, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				colID, name, finalAlias, position, isDefInt, nowStr, nowStr,
			); err != nil {
				return err
			}
			position++

			seen := make(map[string]bool)
			for _, oldID := range col.ImageIDs {
				newID, ok := imageIDMap[oldID]
				if !ok || newID == "" || seen[newID] {
					continue
				}
				pos := len(seen)
				seen[newID] = true
				if _, err := conn.ExecContext(
					ctx,
					`INSERT INTO gallery_collection_items (collection_id, image_id, added_at, position) VALUES (?, ?, ?, ?)`,
					colID, newID, nowStr, pos,
				); err != nil {
					return err
				}
			}
		}
		return invalidateGalleryQueryCachesOnConn(ctx, conn)
	}, db.WithMetricName("restore_gallery_collections"))
	if err == nil {
		s.InvalidateLocalCaches()
	}
	return err
}
