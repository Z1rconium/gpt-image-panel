package galleryarchive

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestExportAndImportArchiveRoundTripAndZipBombGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	imagesDir := filepath.Join(dir, "images")
	_ = os.MkdirAll(imagesDir, 0o755)
	pngBytes := tinyPNG(t)
	_ = os.WriteFile(filepath.Join(imagesDir, "one.png"), pngBytes, 0o600)

	cfg := &config.Config{
		ImagesDir:                  imagesDir,
		MaxFileSizeMB:              10,
		MaxImagePixels:             100_000_000,
		ImportMaxFiles:             100,
		ImportMaxUncompressedMB:    64,
		ImportMaxMetadataBytes:     8 * 1024 * 1024,
		ImportMaxMetadataLineBytes: 1024 * 1024,
		ImportMaxEntries:           100,
		ImportMaxCollections:       50,
		ImportMaxOutputMB:          64,
		ImportMaxCompressionRatio:  20.0,
	}

	zipPath := filepath.Join(dir, "export.zip")
	alias := "cast"
	cols := []gallerystore.ExportedCollection{{
		ID:         "c1",
		Name:       "Characters",
		AssetAlias: &alias,
		IsDefault:  true,
		ImageIDs:   []string{"id1"},
	}}
	rows := []gallerystore.ExportRow{{
		Entry: galleryschema.GalleryEntry{
			ID:        "id1",
			Prompt:    "hero",
			Size:      "1024x1024",
			Filename:  "one.png",
			CreatedAt: "2026-01-01T00:00:00+00:00",
			Favorite:  true,
		},
	}}

	res, err := WriteGalleryZipFile(context.Background(), cfg, cols, rows, zipPath, ExportOptions{
		RequestedCount:          1,
		IncludeEmptyCollections: true,
	})
	if err != nil || res.ExportedCount != 1 || res.BytesTotal <= 0 {
		t.Fatalf("WriteGalleryZipFile=(%+v,%v)", res, err)
	}

	cnt, err := CountImportGalleryEntries(zipPath, cfg)
	if err != nil || cnt != 1 {
		t.Fatalf("CountImportGalleryEntries=(%d,%v)", cnt, err)
	}
	impCols, err := ReadArchiveCollections(zipPath, cfg)
	if err != nil || len(impCols) != 1 || *impCols[0].AssetAlias != "cast" || !impCols[0].IsDefault {
		t.Fatalf("ReadArchiveCollections=(%+v,%v)", impCols, err)
	}
	recs, proc, skipped, err := ParseImportRecords(zipPath, cfg, nil)
	if err != nil || len(recs) != 1 || proc != 1 || skipped != 0 {
		t.Fatalf("ParseImportRecords=(%d,%d,%d,%v)", len(recs), proc, skipped, err)
	}

	// ZIP bomb guard: unsafe path
	badZip := filepath.Join(dir, "bad.zip")
	bf, _ := os.Create(badZip)
	zw := zip.NewWriter(bf)
	w1, _ := zw.Create("../evil.png")
	_, _ = w1.Write([]byte("x"))
	_ = zw.Close()
	_ = bf.Close()
	if _, err := CountImportGalleryEntries(badZip, cfg); err == nil || !strings.Contains(err.Error(), "unsafe paths") {
		t.Fatalf("expected unsafe paths error, got %v", err)
	}
}
