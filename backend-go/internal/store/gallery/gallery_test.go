package gallery

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func openTestGalleryStore(t *testing.T) (*Store, *db.DB, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	imagesDir := filepath.Join(tmp, "images")
	thumbsDir := filepath.Join(imagesDir, "thumbs")
	masksDir := filepath.Join(imagesDir, "masks")
	for _, dir := range []string{imagesDir, thumbsDir, masksDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
		case "IMAGES_DIR":
			return imagesDir, true
		case "THUMBNAILS_DIR":
			return thumbsDir, true
		case "MASKS_DIR":
			return masksDir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	d, err := db.Open(config.NewStore(cfg), observability.NewMetricsStore(100), slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := d.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := d.HandshakeSchema(context.Background()); err != nil {
		t.Fatalf("HandshakeSchema: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return NewStore(d), d, imagesDir
}

func TestGalleryQueriesAndCollections(t *testing.T) {
	t.Parallel()

	s, d, imagesDir := openTestGalleryStore(t)
	ctx := context.Background()

	// Seed 3 entries (one SVG, two PNGs) and one collection
	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		for _, item := range []struct {
			id, prompt, fn, outFmt string
			seq, fav, bytes        int
		}{
			{"id-1", "alpha sunset beach", "a.png", "png", 1, 1, 100},
			{"id-2", "beta mountain", "b.png", "png", 2, 0, 200},
			{"id-3", "gamma vector icon", "c.svg", "svg", 3, 0, 50},
		} {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, model, output_format, api_preset_name, favorite, bytes, sort_seq)
				 VALUES (?, ?, '1024x1024', ?, '2026-01-01T00:00:00+00:00', 'gpt-image-2', ?, 'Default', ?, ?, ?)`,
				item.id, item.prompt, item.fn, item.outFmt, item.fav, item.bytes, item.seq,
			); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO gallery_filter_options (kind, value, ref_count, updated_at)
			 VALUES ('model', 'gpt-image-2', 3, '2026-01-01T00:00:00+00:00'),
			        ('preset', 'Default', 3, '2026-01-01T00:00:00+00:00'),
			        ('size', '1024x1024', 3, '2026-01-01T00:00:00+00:00')`,
		); err != nil {
			return err
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO gallery_collections (id, name, asset_alias, position, is_default, created_at, updated_at)
			 VALUES ('col-1', 'Refs', 'hero', 0, 1, '2026-01-01T00:00:00+00:00', '2026-01-01T00:00:00+00:00')`,
		); err != nil {
			return err
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO gallery_collection_items (collection_id, image_id, added_at, position)
			 VALUES ('col-1', 'id-1', '2026-01-01T00:00:00+00:00', 0),
			        ('col-1', 'id-3', '2026-01-01T00:00:01+00:00', 1)`,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	// Cursor pagination page 1 (size 2) -> next -> prev
	p1, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 2, IncludeTotalBytes: true, IncludeCounts: true, IncludeFilterOptions: true,
	})
	if err != nil {
		t.Fatalf("GetGalleryPage p1: %v", err)
	}
	if p1.Response.Total != 3 || p1.Response.TotalBytes != 350 || len(p1.Response.Images) != 2 || !p1.Response.HasNext || p1.Response.HasPrev {
		t.Fatalf("unexpected p1 response: %+v", p1.Response)
	}
	if p1.Response.Images[0].ID != "id-3" || p1.Response.Images[1].ID != "id-2" || p1.Response.NextCursor == nil {
		t.Fatalf("unexpected p1 order/cursor: %+v", p1.Response)
	}

	p2, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 2, PageSize: 2, IncludeCounts: true, Cursor: *p1.Response.NextCursor, Direction: "next",
	})
	if err != nil {
		t.Fatalf("GetGalleryPage p2: %v", err)
	}
	if len(p2.Response.Images) != 1 || p2.Response.Images[0].ID != "id-1" || !p2.Response.HasPrev || p2.Response.HasNext {
		t.Fatalf("unexpected p2 response: %+v", p2.Response)
	}

	// FTS search
	ftsRes, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 10, Filters: &Filters{Prompt: "sunset beach"}, IncludeCounts: true,
	})
	if err != nil || len(ftsRes.Response.Images) != 1 || ftsRes.Response.Images[0].ID != "id-1" {
		t.Fatalf("FTS search failed: got %+v, err=%v", ftsRes, err)
	}

	// Collection references excludes SVG
	refs, err := s.ListCollectionReferenceEntries(ctx, "col-1")
	if err != nil || refs == nil {
		t.Fatalf("ListCollectionReferenceEntries: %v", err)
	}
	if refs.TotalCount != 2 || refs.SkippedUnsupported != 1 || len(refs.Images) != 1 || refs.Images[0].ID != "id-1" {
		t.Fatalf("unexpected collection refs: %+v", refs)
	}

	// Missing thumbnail enqueues thumbnail_jobs when source image exists on disk
	if err := os.WriteFile(filepath.Join(imagesDir, "a.png"), []byte("png"), 0o644); err != nil {
		t.Fatalf("write a.png: %v", err)
	}
	_, ok, err := s.ResolveGalleryThumbnailPath(ctx, "a.png")
	if err != nil || ok {
		t.Fatalf("expected missing thumbnail to return false, got (%v, %v)", ok, err)
	}
	entry, err := s.GetGalleryEntry(ctx, "id-1")
	if err != nil || entry == nil || entry.ThumbnailStatus != "queued" {
		t.Fatalf("expected queued thumbnail status after enqueue, got %+v (err=%v)", entry, err)
	}

	// Ready thumbnail returns path
	thumbName, _ := media.ThumbnailFilenameForImage("a.png")
	if err := os.WriteFile(filepath.Join(imagesDir, "thumbs", thumbName), []byte("webp"), 0o644); err != nil {
		t.Fatalf("write thumb: %v", err)
	}
	tp, ok, err := s.ResolveGalleryThumbnailPath(ctx, "a.png")
	if err != nil || !ok || tp == "" {
		t.Fatalf("expected ready thumbnail path, got (%q, %v, %v)", tp, ok, err)
	}
}

func TestTotalBytesCacheAndInvalidation(t *testing.T) {
	t.Parallel()

	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()

	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		for _, item := range []struct {
			id, fn string
			bytes  sql.NullInt64
			seq    int
		}{
			{"id-1", "shared.png", sql.NullInt64{Int64: 100, Valid: true}, 1},
			{"id-2", "shared.png", sql.NullInt64{Int64: 250, Valid: true}, 2},
			{"id-3", "other.png", sql.NullInt64{Int64: 400, Valid: true}, 3},
			{"id-4", "null.png", sql.NullInt64{}, 4},
		} {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes, sort_seq)
				 VALUES (?, 'cache prompt', '1024x1024', ?, '2026-01-01T00:00:00+00:00', ?, ?)`,
				item.id, item.fn, item.bytes, item.seq,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	p1, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 10, IncludeCounts: true, IncludeTotalBytes: true,
	})
	if err != nil || p1.Response.TotalBytes != 650 || p1.Response.Total != 4 {
		t.Fatalf("unexpected initial total_bytes/total: %+v (err=%v)", p1, err)
	}

	// Second call should hit cache and still return 650.
	p2, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 10, IncludeCounts: true, IncludeTotalBytes: true,
	})
	if err != nil || p2.Response.TotalBytes != 650 {
		t.Fatalf("unexpected cached total_bytes: %+v (err=%v)", p2, err)
	}

	// UpdateGalleryEntry changing bytes must invalidate total_bytes cache & bump gallery_version.
	if _, err := s.UpdateGalleryEntry(ctx, "id-1", map[string]any{"bytes": int64(500)}); err != nil {
		t.Fatalf("UpdateGalleryEntry: %v", err)
	}

	p3, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 10, IncludeCounts: true, IncludeTotalBytes: true,
	})
	if err != nil || p3.Response.TotalBytes != 900 {
		t.Fatalf("expected invalidated total_bytes=900, got %+v (err=%v)", p3, err)
	}

	// Zero-count short-circuit must still return TotalBytes=0.
	zero, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 10, Filters: &Filters{Prompt: "nonexistent-zero-hit"},
		IncludeCounts: true, IncludeTotalBytes: true,
	})
	if err != nil || zero.Response.Total != 0 || zero.Response.TotalBytes != 0 || len(zero.Response.Images) != 0 {
		t.Fatalf("unexpected zero-count short-circuit response: %+v (err=%v)", zero, err)
	}
}

func TestInclusiveCursorNextPrevAndDeletedCursorFallback(t *testing.T) {
	t.Parallel()

	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()

	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		for i := 1; i <= 6; i++ {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes, sort_seq)
				 VALUES (?, 'alpha sunset prompt', '1024x1024', ?, '2026-01-01T00:00:00+00:00', 100, ?)`,
				fmt.Sprintf("id-%d", i), fmt.Sprintf("f-%d.png", i), i,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	for _, filter := range []*Filters{nil, {Prompt: "alpha sunset"}} {
		p1, err := s.GetGalleryPage(ctx, PageOptions{Page: 1, PageSize: 2, Filters: filter, IncludeCounts: false})
		if err != nil || len(p1.Response.Images) != 2 || p1.Response.Images[0].ID != "id-6" || p1.Response.Images[1].ID != "id-5" {
			t.Fatalf("filter=%v p1 unexpected: %+v (err=%v)", filter, p1, err)
		}
		if p1.Response.HasPrev || !p1.Response.HasNext || p1.Response.NextCursor == nil {
			t.Fatalf("filter=%v p1 flags unexpected: %+v", filter, p1.Response)
		}

		p2, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 2, PageSize: 2, Filters: filter, IncludeCounts: false,
			Cursor: *p1.Response.NextCursor, Direction: "next",
		})
		if err != nil || len(p2.Response.Images) != 2 || p2.Response.Images[0].ID != "id-4" || p2.Response.Images[1].ID != "id-3" {
			t.Fatalf("filter=%v p2 unexpected: %+v (err=%v)", filter, p2, err)
		}
		if !p2.Response.HasPrev || !p2.Response.HasNext || p2.Response.PrevCursor == nil || p2.Response.NextCursor == nil {
			t.Fatalf("filter=%v p2 flags unexpected: %+v", filter, p2.Response)
		}

		p3, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 3, PageSize: 2, Filters: filter, IncludeCounts: false,
			Cursor: *p2.Response.NextCursor, Direction: "next",
		})
		if err != nil || len(p3.Response.Images) != 2 || p3.Response.Images[0].ID != "id-2" || p3.Response.Images[1].ID != "id-1" {
			t.Fatalf("filter=%v p3 unexpected: %+v (err=%v)", filter, p3, err)
		}
		if !p3.Response.HasPrev || p3.Response.HasNext || p3.Response.PrevCursor == nil {
			t.Fatalf("filter=%v p3 flags unexpected: %+v", filter, p3.Response)
		}

		back2, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 2, PageSize: 2, Filters: filter, IncludeCounts: false,
			Cursor: *p3.Response.PrevCursor, Direction: "prev",
		})
		if err != nil || len(back2.Response.Images) != 2 || back2.Response.Images[0].ID != "id-4" || back2.Response.Images[1].ID != "id-3" {
			t.Fatalf("filter=%v back2 unexpected: %+v (err=%v)", filter, back2, err)
		}
		if !back2.Response.HasPrev || !back2.Response.HasNext {
			t.Fatalf("filter=%v back2 flags unexpected: %+v", filter, back2.Response)
		}

		back1, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 2, Filters: filter, IncludeCounts: false,
			Cursor: *back2.Response.PrevCursor, Direction: "prev",
		})
		if err != nil || len(back1.Response.Images) != 2 || back1.Response.Images[0].ID != "id-6" || back1.Response.Images[1].ID != "id-5" {
			t.Fatalf("filter=%v back1 unexpected: %+v (err=%v)", filter, back1, err)
		}
		if back1.Response.HasPrev || !back1.Response.HasNext {
			t.Fatalf("filter=%v back1 flags unexpected: %+v", filter, back1.Response)
		}
	}

	// Deleted cursor fallback on next & prev.
	p1, _ := s.GetGalleryPage(ctx, PageOptions{Page: 1, PageSize: 2, Filters: &Filters{Prompt: "alpha sunset"}})
	p3, _ := s.GetGalleryPage(ctx, PageOptions{Page: 3, PageSize: 2, Filters: &Filters{Prompt: "alpha sunset"}, Cursor: EncodeGalleryCursor(3, "id-3"), Direction: "next"})

	deleteID := func(id string) {
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			_, err := conn.ExecContext(ctx, `DELETE FROM gallery_entries WHERE id = ?`, id)
			return err
		}); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
	}

	deleteID("id-5")
	nextAfterDel, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 2, PageSize: 2, Filters: &Filters{Prompt: "alpha sunset"},
		Cursor: *p1.Response.NextCursor, Direction: "next",
	})
	if err != nil || len(nextAfterDel.Response.Images) != 2 || nextAfterDel.Response.Images[0].ID != "id-4" || !nextAfterDel.Response.HasPrev || !nextAfterDel.Response.HasNext {
		t.Fatalf("deleted cursor next with remaining prev unexpected: %+v (err=%v)", nextAfterDel, err)
	}

	deleteID("id-6")
	nextAtHead, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 2, PageSize: 2, Filters: &Filters{Prompt: "alpha sunset"},
		Cursor: *p1.Response.NextCursor, Direction: "next",
	})
	if err != nil || len(nextAtHead.Response.Images) != 2 || nextAtHead.Response.Images[0].ID != "id-4" || nextAtHead.Response.HasPrev || !nextAtHead.Response.HasNext {
		t.Fatalf("deleted cursor next at head unexpected: %+v (err=%v)", nextAtHead, err)
	}

	deleteID("id-2")
	prevAfterDel, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 2, PageSize: 2, Filters: &Filters{Prompt: "alpha sunset"},
		Cursor: *p3.Response.PrevCursor, Direction: "prev",
	})
	if err != nil || len(prevAfterDel.Response.Images) != 2 || prevAfterDel.Response.Images[0].ID != "id-4" || prevAfterDel.Response.HasPrev || !prevAfterDel.Response.HasNext {
		t.Fatalf("deleted cursor prev with remaining next unexpected: %+v (err=%v)", prevAfterDel, err)
	}

	deleteID("id-1")
	prevAtTail, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 2, PageSize: 2, Filters: &Filters{Prompt: "alpha sunset"},
		Cursor: *p3.Response.PrevCursor, Direction: "prev",
	})
	if err != nil || len(prevAtTail.Response.Images) != 2 || prevAtTail.Response.Images[0].ID != "id-4" || prevAtTail.Response.HasPrev || prevAtTail.Response.HasNext {
		t.Fatalf("deleted cursor prev at tail unexpected: %+v (err=%v)", prevAtTail, err)
	}
}

func TestPromptSearchOptimizationParity(t *testing.T) {
	t.Parallel()

	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()

	// Seed 900 rows covering:
	// - non-monotonic sort_seq vs rowid
	// - tied sort_seq ordered by id DESC
	// - ASCII, CJK, non-ASCII cased ("café"), and LIKE wildcards/quotes
	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(
			ctx,
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, model, bytes, sort_seq)
			 VALUES (?, ?, '1024x1024', ?, '2026-01-01T00:00:00+00:00', 'gpt-image-2', 128, ?)`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		for i := 0; i < 900; i++ {
			id := fmt.Sprintf("row-%04d", i)
			prompt := fmt.Sprintf("benchmark prompt %d", i%10)
			seq := int64(i + 1)
			switch i {
			case 5:
				// Early rowid bumped to highest sort_seq to verify we do NOT rely on rowid order.
				prompt = "benchmark prompt 4 boosted"
				seq = 5000
			case 10, 11:
				// Tied sort_seq to verify id DESC tie-break.
				prompt = "benchmark prompt 4 tied"
				seq = 4000
			case 12:
				prompt = "赛博朋克夜景城市 skyline"
				seq = 3900
			case 13:
				prompt = "café latte art"
				seq = 3800
			case 14:
				prompt = `100% pure_test \ "quote" literal`
				seq = 3700
			case 15:
				prompt = `100X pureZtest \ "quote" decoy`
				seq = 3699
			}
			if _, err := stmt.ExecContext(ctx, id, prompt, id+".png", seq); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	// 1. Common ASCII prompt (uses bounded window fast path) must preserve exact (sort_seq DESC, id DESC) order.
	for _, includeCounts := range []bool{true, false} {
		p1, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 5, Filters: &Filters{Prompt: "benchmark prompt 4"}, IncludeCounts: includeCounts,
		})
		if err != nil {
			t.Fatalf("includeCounts=%v p1 err: %v", includeCounts, err)
		}
		gotIDs := make([]string, len(p1.Response.Images))
		for i, img := range p1.Response.Images {
			gotIDs[i] = img.ID
		}
		wantPrefix := []string{"row-0005", "row-0011", "row-0010", "row-0894", "row-0884"}
		if !reflect.DeepEqual(gotIDs, wantPrefix) {
			t.Fatalf("includeCounts=%v gotIDs=%v, want %v", includeCounts, gotIDs, wantPrefix)
		}
		if p1.Response.NextCursor == nil {
			t.Fatalf("expected NextCursor")
		}
		p2, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 2, PageSize: 5, Filters: &Filters{Prompt: "benchmark prompt 4"},
			IncludeCounts: includeCounts, Cursor: *p1.Response.NextCursor, Direction: "next",
		})
		if err != nil || len(p2.Response.Images) != 5 || p2.Response.Images[0].ID != "row-0874" || !p2.Response.HasPrev {
			t.Fatalf("includeCounts=%v p2 unexpected: %+v (err=%v)", includeCounts, p2, err)
		}
		back1, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 5, Filters: &Filters{Prompt: "benchmark prompt 4"},
			IncludeCounts: includeCounts, Cursor: *p2.Response.PrevCursor, Direction: "prev",
		})
		if err != nil {
			t.Fatalf("includeCounts=%v prev err: %v", includeCounts, err)
		}
		backIDs := make([]string, len(back1.Response.Images))
		for i, img := range back1.Response.Images {
			backIDs[i] = img.ID
		}
		if !reflect.DeepEqual(backIDs, wantPrefix) || back1.Response.HasPrev || !back1.Response.HasNext {
			t.Fatalf("includeCounts=%v back1=%v flags=(%v,%v), want %v", includeCounts, backIDs, back1.Response.HasPrev, back1.Response.HasNext, wantPrefix)
		}
	}

	// 2. CJK prompt (bounded window miss -> Stride-3 FTS fallback).
	cjk, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 5, Filters: &Filters{Prompt: "赛博朋克夜景城市"}, IncludeCounts: false,
	})
	if err != nil || len(cjk.Response.Images) != 1 || cjk.Response.Images[0].ID != "row-0012" {
		t.Fatalf("CJK search unexpected: %+v (err=%v)", cjk, err)
	}

	// 3. Non-ASCII cased query ("CAFÉ") must fall back to FTS5 phrase matching and match "café".
	cafe, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 5, Filters: &Filters{Prompt: "CAFÉ"}, IncludeCounts: true,
	})
	if err != nil || cafe.Response.Total != 1 || len(cafe.Response.Images) != 1 || cafe.Response.Images[0].ID != "row-0013" {
		t.Fatalf("non-ASCII case-insensitive search unexpected: %+v (err=%v)", cafe, err)
	}

	// 4. LIKE wildcards and quotes must match literally, excluding decoy row-0015.
	lit, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 5, Filters: &Filters{Prompt: `100% pure_test \ "quote"`}, IncludeCounts: true,
	})
	if err != nil || lit.Response.Total != 1 || len(lit.Response.Images) != 1 || lit.Response.Images[0].ID != "row-0014" {
		t.Fatalf("literal wildcard/quote search unexpected: %+v (err=%v)", lit, err)
	}
}

func TestResolveGalleryThumbnailSkipsWriteTxWhenPopulated(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	imagesDir := filepath.Join(tmp, "images")
	thumbsDir := filepath.Join(imagesDir, "thumbs")
	masksDir := filepath.Join(imagesDir, "masks")
	for _, dir := range []string{imagesDir, thumbsDir, masksDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
		case "IMAGES_DIR":
			return imagesDir, true
		case "THUMBNAILS_DIR":
			return thumbsDir, true
		case "MASKS_DIR":
			return masksDir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	metrics := observability.NewMetricsStore(100)
	d, err := db.Open(config.NewStore(cfg), metrics, slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := d.HandshakeSchema(ctx); err != nil {
		t.Fatalf("HandshakeSchema: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	s := NewStore(d)

	filename := "thumb-fast.png"
	if err := os.WriteFile(filepath.Join(imagesDir, filename), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	thumbName, ok := media.ThumbnailFilenameForImage(filename)
	if !ok {
		t.Fatal("ThumbnailFilenameForImage failed")
	}
	if err := os.WriteFile(filepath.Join(thumbsDir, thumbName), []byte("webp"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO gallery_entries (
				id, created_at, prompt, model, quality, size, filename, thumbnail_filename, output_format, api_preset_name, bytes, sort_seq
			) VALUES ('g-thumb-1', '2026-01-01T00:00:00.000Z', 'p', 'gpt', 'high', '1024x1024', ?, ?, 'png', 'Default', 100, 1)
		`, filename, thumbName)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	path, ready, enqueued, err := s.ResolveGalleryThumbnailPathWithEnqueue(ctx, filename)
	if err != nil || !ready || enqueued || path == "" {
		t.Fatalf("ResolveGalleryThumbnailPathWithEnqueue got path=%q ready=%v enqueued=%v err=%v", path, ready, enqueued, err)
	}
	if snap := metrics.Snapshot(); snap.TimingsMs["db.resolve_gallery_thumbnail"].Count != 1 {
		t.Fatalf("expected 1 resolve_gallery_thumbnail read, got %+v", snap.TimingsMs["db.resolve_gallery_thumbnail"])
	}

	// When thumbnail_filename is NULL, it backfills via BestEffortWriteTx.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE gallery_entries SET thumbnail_filename = NULL WHERE id = 'g-thumb-1'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	path, ready, enqueued, err = s.ResolveGalleryThumbnailPathWithEnqueue(ctx, filename)
	if err != nil || !ready || enqueued || path == "" {
		t.Fatalf("backfill resolve got path=%q ready=%v enqueued=%v err=%v", path, ready, enqueued, err)
	}
	var gotThumb sql.NullString
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT thumbnail_filename FROM gallery_entries WHERE id = 'g-thumb-1'`).Scan(&gotThumb)
	}); err != nil {
		t.Fatal(err)
	}
	if !gotThumb.Valid || gotThumb.String != thumbName {
		t.Fatalf("expected backfilled thumbnail_filename=%q, got %+v", thumbName, gotThumb)
	}
}
