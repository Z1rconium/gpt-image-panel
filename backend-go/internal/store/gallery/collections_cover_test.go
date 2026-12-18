package gallery

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// legacyCollectionSelectSQL is the pre-01 shape that ran the correlated
// cover subquery twice (once for cover_image_id, once for cover_filename).
// The equivalence test below runs it side by side with the merged
// collectionSelectSQL and requires field-by-field identical results.
const legacyCollectionSelectSQL = `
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
		(
			SELECT e.id
			FROM gallery_collection_items AS items
			JOIN gallery_entries AS e ON e.id = items.image_id
			WHERE items.collection_id = c.id
			ORDER BY e.sort_seq DESC, e.id DESC
			LIMIT 1
		) AS cover_image_id,
		(
			SELECT e.filename
			FROM gallery_collection_items AS items
			JOIN gallery_entries AS e ON e.id = items.image_id
			WHERE items.collection_id = c.id
			ORDER BY e.sort_seq DESC, e.id DESC
			LIMIT 1
		) AS cover_filename
	FROM gallery_collections AS c
`

// runCollectionSelect runs one collectionSelect variant and returns every
// row scanned through the production scanCollection path.
func runCollectionSelect(t *testing.T, d *db.DB, ctx context.Context, baseSQL, suffix string, args ...any) []galleryschema.GalleryCollection {
	t.Helper()
	var out []galleryschema.GalleryCollection
	err := d.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, baseSQL+suffix, args...)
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
	})
	if err != nil {
		t.Fatalf("runCollectionSelect: %v", err)
	}
	return out
}

// TestCollectionCoverQueryEquivalence verifies plan item 01: the merged
// LEFT JOIN cover query returns field-by-field identical results to the
// legacy double-subquery shape across the required edge scenarios.
func TestCollectionCoverQueryEquivalence(t *testing.T) {
	t.Parallel()
	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()

	// Seed edge-case entries:
	//   - img-a/img-b share sort_seq (tie broken by id DESC).
	//   - img-c has the highest sort_seq but is manually positioned first.
	//   - img-shared belongs to two collections.
	//   - img-gone is the cover of col-del and is then deleted.
	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		entries := []struct {
			id, filename string
			seq          int
		}{
			{"img-a", "a.png", 5},
			{"img-b", "b.png", 5}, // same sort_seq as img-a
			{"img-c", "c.png", 9}, // highest sort_seq
			{"img-d", "d.png", 1},
			{"img-shared", "shared.png", 7},
			{"img-gone", "gone.png", 100},
			{"img-null", "null.png", 3},
		}
		for _, e := range entries {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO gallery_entries (id, prompt, size, filename, created_at, favorite, bytes, sort_seq)
				VALUES (?, 'cover prompt', '1024x1024', ?, '2026-01-01T00:00:00+00:00', 0, 100, ?)`,
				e.id, e.filename, e.seq); err != nil {
				return err
			}
		}
		cols := []struct {
			id, name string
			pos      int
		}{
			{"col-empty", "Empty", 0},
			{"col-tie", "Tie", 1},
			{"col-manual", "Manual", 2},
			{"col-share1", "Share1", 3},
			{"col-share2", "Share2", 4},
			{"col-del", "Del", 5},
			{"col-nullseq", "NullSeq", 6},
		}
		for _, c := range cols {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO gallery_collections (id, name, asset_alias, position, is_default, created_at, updated_at)
				VALUES (?, ?, NULL, ?, 0, '2026-01-01T00:00:00+00:00', '2026-01-01T00:00:00+00:00')`,
				c.id, c.name, c.pos); err != nil {
				return err
			}
		}
		// col-empty: no items.
		// col-tie: img-a and img-b share sort_seq=5; cover must be img-b (id DESC).
		// col-manual: img-c has top sort_seq but manual position 0 on img-d;
		//   cover follows sort_seq (img-c), not manual position.
		// col-share1/col-share2: both contain img-shared.
		// col-del: img-gone is cover, deleted later.
		// col-nullseq: item with NULL sort_seq entry.
		items := []struct {
			col, img string
			pos      any
			added    string
		}{
			{"col-tie", "img-a", 0, "2026-01-01T00:00:01+00:00"},
			{"col-tie", "img-b", 1, "2026-01-01T00:00:02+00:00"},
			{"col-manual", "img-d", 0, "2026-01-01T00:00:01+00:00"},
			{"col-manual", "img-c", 1, "2026-01-01T00:00:02+00:00"},
			{"col-share1", "img-shared", 0, "2026-01-01T00:00:01+00:00"},
			{"col-share1", "img-a", 1, "2026-01-01T00:00:02+00:00"},
			{"col-share2", "img-shared", 0, "2026-01-01T00:00:01+00:00"},
			{"col-del", "img-gone", 0, "2026-01-01T00:00:01+00:00"},
			{"col-del", "img-d", 1, "2026-01-01T00:00:02+00:00"},
			{"col-nullseq", "img-null", nil, "2026-01-01T00:00:01+00:00"},
		}
		for _, it := range items {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO gallery_collection_items (collection_id, image_id, added_at, position)
				VALUES (?, ?, ?, ?)`, it.col, it.img, it.added, it.pos); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	compareAll := func(stage string) {
		t.Helper()
		legacy := runCollectionSelect(t, d, ctx, legacyCollectionSelectSQL, ` ORDER BY c.position ASC, c.created_at ASC, c.id ASC`)
		merged := runCollectionSelect(t, d, ctx, collectionSelectSQL, ` ORDER BY c.position ASC, c.created_at ASC, c.id ASC`)
		if !reflect.DeepEqual(legacy, merged) {
			t.Fatalf("%s: list mismatch\nlegacy: %+v\nmerged: %+v", stage, legacy, merged)
		}
		for _, c := range legacy {
			lOne := runCollectionSelect(t, d, ctx, legacyCollectionSelectSQL, ` WHERE c.id = ?`, c.ID)
			mOne := runCollectionSelect(t, d, ctx, collectionSelectSQL, ` WHERE c.id = ?`, c.ID)
			if !reflect.DeepEqual(lOne, mOne) {
				t.Fatalf("%s: detail mismatch for %s\nlegacy: %+v\nmerged: %+v", stage, c.ID, lOne, mOne)
			}
		}
	}

	compareAll("initial")

	// Public API agrees with the merged SQL and empty cover stays NULL.
	list, err := s.ListGalleryCollections(ctx)
	if err != nil {
		t.Fatalf("ListGalleryCollections: %v", err)
	}
	byID := map[string]galleryschema.GalleryCollection{}
	for _, c := range list {
		byID[c.ID] = c
	}
	if c := byID["col-empty"]; c.CoverImageID != nil || c.CoverFilename != nil || c.ImageCount != 0 {
		t.Fatalf("empty collection cover must be NULL/0, got %+v", c)
	}
	if c := byID["col-tie"]; c.CoverImageID == nil || *c.CoverImageID != "img-b" {
		t.Fatalf("tie cover must be img-b (id DESC), got %+v", c.CoverImageID)
	}
	if c := byID["col-manual"]; c.CoverImageID == nil || *c.CoverImageID != "img-c" {
		t.Fatalf("manual-order cover must follow sort_seq (img-c), got %+v", c.CoverImageID)
	}
	if c := byID["col-share1"]; c.CoverImageID == nil || *c.CoverImageID != "img-shared" {
		t.Fatalf("share1 cover must be img-shared, got %+v", c.CoverImageID)
	}
	if c := byID["col-share2"]; c.CoverImageID == nil || *c.CoverImageID != "img-shared" {
		t.Fatalf("share2 cover must be img-shared, got %+v", c.CoverImageID)
	}
	if c := byID["col-del"]; c.CoverImageID == nil || *c.CoverImageID != "img-gone" {
		t.Fatalf("col-del cover must be img-gone before delete, got %+v", c.CoverImageID)
	}

	// Delete the cover image; the cover must fall through to the next item
	// (img-d) and both SQL shapes must still agree (read-after-write).
	if _, _, err := s.DeleteGalleryImages(ctx, []string{"img-gone"}); err != nil {
		t.Fatalf("DeleteGalleryImages: %v", err)
	}
	compareAll("after-cover-delete")
	after, err := s.GetGalleryCollection(ctx, "col-del")
	if err != nil || after == nil {
		t.Fatalf("GetGalleryCollection after delete: %v", err)
	}
	if after.CoverImageID == nil || *after.CoverImageID != "img-d" {
		t.Fatalf("after deleting cover, cover must fall through to img-d, got %+v", after.CoverImageID)
	}

	// Write-after-read through the public mutation path stays consistent.
	if _, _, err := s.AddGalleryCollectionItems(ctx, "col-empty", []string{"img-a", "img-c"}); err != nil {
		t.Fatalf("AddGalleryCollectionItems: %v", err)
	}
	compareAll("after-add-to-empty")
	added, err := s.GetGalleryCollection(ctx, "col-empty")
	if err != nil || added == nil {
		t.Fatalf("GetGalleryCollection col-empty after add: %v", err)
	}
	if added.CoverImageID == nil || *added.CoverImageID != "img-c" || added.ImageCount != 2 {
		t.Fatalf("col-empty after add must have cover img-c and count 2, got %+v", added)
	}
}
