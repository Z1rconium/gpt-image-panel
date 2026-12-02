package gallery

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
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
