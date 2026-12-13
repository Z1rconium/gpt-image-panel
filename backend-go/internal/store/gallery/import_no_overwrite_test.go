package gallery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

// onePixelPNG returns a 1x1 PNG with the requested fill color so each staged
// record has different bytes but the same dimensions.
func onePixelPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	im := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	im.SetNRGBA(0, 0, color.NRGBA{R: r, G: g, B: b, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestImportGalleryEntriesNeverOverwritesExistingFiles reproduces the P0-1
// finding: importing cat.png, cat_1.png, then cat.png again must yield three
// distinct files and leave the first two images' bytes untouched.
func TestImportGalleryEntriesNeverOverwritesExistingFiles(t *testing.T) {
	t.Parallel()
	s, d, imagesDir := openTestGalleryStore(t)
	ctx := context.Background()

	pngs := map[string][]byte{
		"cat.png":   onePixelPNG(t, 1, 0, 0),
		"cat_1.png": onePixelPNG(t, 0, 1, 0),
	}
	fileHash := func(name string) string {
		b, err := os.ReadFile(filepath.Join(imagesDir, name))
		if err != nil {
			t.Fatal(err)
		}
		return sha256Hex(b)
	}

	importOne := func(id, name string) {
		t.Helper()
		rec := stageTestImportRecord(t, d.Config(), id, pngs[name], name, map[string]any{"id": id, "filename": name})
		if n, err := s.ImportGalleryEntries(ctx, []ImportRecord{rec}, nil); err != nil || n != 1 {
			t.Fatalf("ImportGalleryEntries(%s): n=%d err=%v", name, n, err)
		}
	}

	importOne("a", "cat.png")
	importOne("b", "cat_1.png")
	before := fileHash("cat.png")
	beforeSecond := fileHash("cat_1.png")
	importOne("c", "cat.png")

	var rows, distinct int
	if err := d.Read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT filename) FROM gallery_entries`).Scan(&rows, &distinct)
	}); err != nil {
		t.Fatal(err)
	}
	if rows != 3 || distinct != 3 {
		t.Fatalf("expected 3 rows with 3 distinct filenames, got rows=%d distinct=%d", rows, distinct)
	}
	if after := fileHash("cat.png"); after != before {
		t.Fatal("first cat.png was overwritten by the third import")
	}
	if after := fileHash("cat_1.png"); after != beforeSecond {
		t.Fatal("cat_1.png was overwritten by the third import")
	}
	if _, err := os.Stat(filepath.Join(imagesDir, "cat_2.png")); err != nil {
		t.Fatalf("third import should have published cat_2.png: %v", err)
	}
}

// TestImportGalleryEntriesReplayedIDCreatesNewRow covers the insert-only
// separation from generation replay: importing an ID that another writer
// inserted after the pre-batch read must create a new row, never update the
// existing one (P0-1 race window).
func TestImportGalleryEntriesReplayedIDCreatesNewRow(t *testing.T) {
	t.Parallel()
	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()

	rec := stageTestImportRecord(t, d.Config(), "dup-id", onePixelPNG(t, 9, 9, 9), "dup.png", map[string]any{"id": "dup-id", "filename": "dup.png"})
	if n, err := s.ImportGalleryEntries(ctx, []ImportRecord{rec}, nil); err != nil || n != 1 {
		t.Fatalf("first import: n=%d err=%v", n, err)
	}

	// Simulate the race window: the same ID already exists when the second
	// batch starts. Insert-only semantics must give the new bytes their own
	// row instead of replacing the first one.
	rec2 := stageTestImportRecord(t, d.Config(), "dup-id-2", onePixelPNG(t, 8, 8, 8), "dup.png", map[string]any{"id": "dup-id", "filename": "dup.png"})
	if n, err := s.ImportGalleryEntries(ctx, []ImportRecord{rec2}, nil); err != nil || n != 1 {
		t.Fatalf("replayed import: n=%d err=%v", n, err)
	}

	var rows int
	if err := d.Read(ctx, func(c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`).Scan(&rows)
	}); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("expected 2 rows after replayed ID import, got %d", rows)
	}
}
