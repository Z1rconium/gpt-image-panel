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
	parsed, err := ParseImportArchive(zipPath, cfg, nil)
	if err != nil || len(parsed.Records) != 1 || parsed.Processed != 1 || parsed.Skipped != 0 || len(parsed.Collections) != 1 {
		t.Fatalf("ParseImportArchive=(%+v,%v)", parsed, err)
	}
	defer gallerystore.CleanupImportRecords(parsed.Records)
	rec := parsed.Records[0]
	if rec.TempPath == "" || rec.Bytes <= 0 || rec.SHA256 == "" || rec.Width <= 0 || rec.Height <= 0 {
		t.Fatalf("staged record missing metadata: %+v", rec)
	}
	if _, statErr := os.Stat(rec.TempPath); statErr != nil {
		t.Fatalf("staged temp file missing: %v", statErr)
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

func newImportTestConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	imagesDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return &config.Config{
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
	}, imagesDir
}

// listGalleryImageFiles lists regular files directly inside ImagesDir, ignoring the staging dir.
func listGalleryImageFiles(t *testing.T, imagesDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(imagesDir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		out = append(out, e.Name())
	}
	return out
}

func TestParseImportArchiveStreamsMembersAndCleansUpOnError(t *testing.T) {
	t.Parallel()
	cfg, imagesDir := newImportTestConfig(t)
	pngBytes := tinyPNG(t)
	zipPath := filepath.Join(filepath.Dir(imagesDir), "import.zip")

	// NDJSON order is image-first, so an invalid collection is only detected after the image
	// was already staged: the staged temp file must not survive the failed parse.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	metaW, err := zw.Create("metadata.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"image","image":{"id":"src-1","filename":"one.png","prompt":"hi","size":"auto"}}`,
		`{"type":"collection","collection":{"name":"Bad","asset_alias":"bad alias","image_ids":["src-1"]}}`,
	}
	for _, line := range lines {
		if _, err := metaW.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	imgW, err := zw.Create("images/one.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := imgW.Write(pngBytes); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zipPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ParseImportArchive(zipPath, cfg, nil); err == nil {
		t.Fatal("expected invalid collection metadata to fail the parse")
	}
	if released := listGalleryImageFiles(t, imagesDir); len(released) != 0 {
		t.Fatalf("failed parse left files in the gallery directory: %v", released)
	}
	if staging, err := os.ReadDir(gallerystore.ImportStagingDir(cfg)); err == nil && len(staging) != 0 {
		t.Fatalf("failed parse left staging files behind: %v", staging)
	}

	// A second archive with valid metadata stages each member once and hands back metadata.
	var okBuf bytes.Buffer
	okZip := zip.NewWriter(&okBuf)
	okMeta, err := okZip.Create("metadata.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := okMeta.Write([]byte(`{"type":"image","image":{"id":"src-2","filename":"two.png","prompt":"hi","size":"auto"}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	okImg, err := okZip.Create("images/two.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := okImg.Write(pngBytes); err != nil {
		t.Fatal(err)
	}
	if err := okZip.Close(); err != nil {
		t.Fatal(err)
	}
	okPath := filepath.Join(filepath.Dir(imagesDir), "import-ok.zip")
	if err := os.WriteFile(okPath, okBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseImportArchive(okPath, cfg, nil)
	if err != nil {
		t.Fatalf("ParseImportArchive: %v", err)
	}
	defer gallerystore.CleanupImportRecords(parsed.Records)
	if len(parsed.Records) != 1 {
		t.Fatalf("expected one staged record, got %d", len(parsed.Records))
	}
	if published := listGalleryImageFiles(t, imagesDir); len(published) != 0 {
		t.Fatalf("staged members must not land in the gallery directory: %v", published)
	}
	staged, err := os.ReadDir(gallerystore.ImportStagingDir(cfg))
	if err != nil || len(staged) != 1 || !strings.HasSuffix(staged[0].Name(), ".tmp") {
		t.Fatalf("expected exactly one staged temp file, got %v err=%v", staged, err)
	}
	if count, err := CountImportGalleryEntries(okPath, cfg); err != nil || count != 1 {
		t.Fatalf("CountImportGalleryEntries=(%d,%v)", count, err)
	}
	if cols, err := ReadArchiveCollections(okPath, cfg); err != nil || len(cols) != 0 {
		t.Fatalf("ReadArchiveCollections=(%+v,%v)", cols, err)
	}

	// metadata.json without an images list must fail validation in both Count and Parse.
	for _, metaBody := range []string{`{}`, `{"images": "bad"}`} {
		var badBuf bytes.Buffer
		badZip := zip.NewWriter(&badBuf)
		mw, err := badZip.Create("metadata.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mw.Write([]byte(metaBody)); err != nil {
			t.Fatal(err)
		}
		if err := badZip.Close(); err != nil {
			t.Fatal(err)
		}
		badPath := filepath.Join(filepath.Dir(imagesDir), "bad-images.zip")
		if err := os.WriteFile(badPath, badBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := CountImportGalleryEntries(badPath, cfg); err == nil || !strings.Contains(err.Error(), "metadata.json images must be a list") {
			t.Fatalf("CountImportGalleryEntries(%s) expected images-list error, got %v", metaBody, err)
		}
		if _, err := ParseImportArchive(badPath, cfg, nil); err == nil || !strings.Contains(err.Error(), "metadata.json images must be a list") {
			t.Fatalf("ParseImportArchive(%s) expected images-list error, got %v", metaBody, err)
		}
	}
}
