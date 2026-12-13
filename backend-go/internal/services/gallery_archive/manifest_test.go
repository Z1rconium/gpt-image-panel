package galleryarchive

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

func staticRowSource(rows []gallerystore.ExportRow) ExportRowSource {
	return func(yield func(gallerystore.ExportRow, string) error) error {
		for _, row := range rows {
			if err := yield(row, ""); err != nil {
				return err
			}
		}
		return nil
	}
}

func manifestRow(id, filename string) gallerystore.ExportRow {
	return gallerystore.ExportRow{Entry: galleryschema.GalleryEntry{ID: id, Filename: filename}}
}

type archiveMetadataDoc struct {
	SchemaVersion int              `json:"schema_version"`
	ExportedAt    string           `json:"exported_at"`
	Images        []map[string]any `json:"images"`
	Collections   []map[string]any `json:"collections"`
	Skipped       []map[string]any `json:"skipped"`
}

func zipOrDie(raw []byte) (*zip.Reader, error) {
	return zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
}

func parseArchiveMetadata(t *testing.T, zr *zip.Reader) archiveMetadataDoc {
	t.Helper()
	for _, f := range zr.File {
		if f.Name != "metadata.json" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open metadata.json: %v", err)
		}
		raw, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read metadata.json: %v", err)
		}
		var doc archiveMetadataDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("metadata.json unmarshal: %v; head=%s", err, raw[:min(len(raw), 512)])
		}
		return doc
	}
	t.Fatalf("metadata.json not found in archive")
	return archiveMetadataDoc{}
}

// TestManifestReplayRoundTrip writes a manifest via PreflightDirectExport and
// requires StreamGalleryZipFromManifest to reproduce the same image set and
// order, and to report rows that vanished from the gallery between preflight
// and encoding as skipped (gallery_entry_missing) instead of archiving them.
func TestManifestReplayRoundTrip(t *testing.T) {
	dir := t.TempDir()
	imagesDir := filepath.Join(dir, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatalf("mkdir images: %v", err)
	}
	cfg := &config.Config{ImagesDir: imagesDir, DataDir: dir}
	for _, fn := range []string{"one.png", "two.png", "gone.png"} {
		if err := os.WriteFile(filepath.Join(imagesDir, fn), []byte("png:"+fn), 0o600); err != nil {
			t.Fatalf("write %s: %v", fn, err)
		}
	}
	tempDir := filepath.Join(dir, "exports")

	rows := []gallerystore.ExportRow{
		{Entry: galleryschema.GalleryEntry{ID: "r3", Filename: "gone.png"}},
		{Entry: galleryschema.GalleryEntry{ID: "r1", Filename: "one.png"}},
		{Entry: galleryschema.GalleryEntry{ID: "r2", Filename: "two.png"}},
	}
	manifest, err := PreflightDirectExport(context.Background(), cfg, staticRowSource(rows), tempDir, "replay")
	if err != nil {
		t.Fatalf("PreflightDirectExport: %v", err)
	}
	defer manifest.Discard()
	if manifest.MatchedCount != 3 || manifest.ExportableCount != 3 || manifest.SkippedCount != 0 {
		t.Fatalf("unexpected preflight counts: %+v", manifest)
	}

	filenames := map[string]string{"r1": "one.png", "r2": "two.png", "r3": "gone.png"}
	var buf bytes.Buffer
	res, err := StreamGalleryZipFromManifest(context.Background(), cfg, nil, manifest, func(ctx context.Context, ids []string) ([]gallerystore.ExportRow, error) {
		if len(ids) != 3 {
			t.Fatalf("expected 3 ids per fetch, got %d", len(ids))
		}
		out := make([]gallerystore.ExportRow, len(ids))
		for i, id := range ids {
			out[i] = manifestRow(id, filenames[id])
		}
		return out, nil
	}, &buf, ExportOptions{RequestedCount: 3})
	if err != nil {
		t.Fatalf("StreamGalleryZipFromManifest: %v", err)
	}
	if res.ExportedCount != 3 || res.MissingCount != 0 || res.RequestedCount != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
	zr, err := zipOrDie(buf.Bytes())
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	meta := parseArchiveMetadata(t, zr)
	gotOrder := make([]string, 0, len(meta.Images))
	for _, img := range meta.Images {
		gotOrder = append(gotOrder, img["id"].(string))
	}
	if want := []string{"r3", "r1", "r2"}; len(gotOrder) != 3 || gotOrder[0] != want[0] || gotOrder[1] != want[1] || gotOrder[2] != want[2] {
		t.Fatalf("manifest order not preserved: %v", gotOrder)
	}

	// Same manifest, rows all vanished mid-flight: everything lands in skipped[].
	var buf2 bytes.Buffer
	res2, err := StreamGalleryZipFromManifest(context.Background(), cfg, nil, manifest, func(ctx context.Context, ids []string) ([]gallerystore.ExportRow, error) {
		return []gallerystore.ExportRow{}, nil
	}, &buf2, ExportOptions{RequestedCount: 3})
	if err != nil {
		t.Fatalf("StreamGalleryZipFromManifest vanished: %v", err)
	}
	if res2.ExportedCount != 0 || res2.MissingCount != 3 {
		t.Fatalf("unexpected vanished result: %+v", res2)
	}
	zr2, err := zipOrDie(buf2.Bytes())
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	meta2 := parseArchiveMetadata(t, zr2)
	if len(meta2.Skipped) != 3 {
		t.Fatalf("expected 3 skipped entries, got %v", meta2.Skipped)
	}
	for _, sk := range meta2.Skipped {
		if sk["reason"] != "gallery_entry_missing" {
			t.Fatalf("unexpected skip reason %v", sk)
		}
	}
}

// TestPreflightDirectExportQuotaAndCleanup requires the manifest temp file to be
// bounded by the quota and removed when the preflight aborts.
func TestPreflightDirectExportQuotaAndCleanup(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ImagesDir: filepath.Join(dir, "images"), DataDir: dir}
	tempDir := filepath.Join(dir, "exports")

	rows := make([]gallerystore.ExportRow, 0, 64)
	for i := 0; i < 64; i++ {
		rows = append(rows, manifestRow(fmt.Sprintf("r%03d", i), fmt.Sprintf("img%03d.png", i)))
	}

	old := exportManifestMaxBytes
	exportManifestMaxBytes = 512
	defer func() { exportManifestMaxBytes = old }()

	manifest, err := PreflightDirectExport(context.Background(), cfg, staticRowSource(rows), tempDir, "quota")
	if err == nil || manifest != nil {
		t.Fatalf("expected quota error without manifest, got manifest=%+v err=%v", manifest, err)
	}
	// No manifest temp file may survive a failed preflight.
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("preflight failure left files behind: %v", entries)
	}
}

// TestPreflightDirectExportCancelCleanup requires the manifest temp file to be
// removed when the context is cancelled mid-preflight.
func TestPreflightDirectExportCancelCleanup(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ImagesDir: filepath.Join(dir, "images"), DataDir: dir}
	tempDir := filepath.Join(dir, "exports")

	rows := make([]gallerystore.ExportRow, 0, 64)
	for i := 0; i < 64; i++ {
		rows = append(rows, manifestRow(fmt.Sprintf("c%03d", i), fmt.Sprintf("img%03d.png", i)))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	manifest, err := PreflightDirectExport(ctx, cfg, staticRowSource(rows), tempDir, "cancel")
	if err == nil || manifest != nil {
		t.Fatalf("expected cancellation error without manifest, got manifest=%+v err=%v", manifest, err)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("cancelled preflight left files behind: %v", entries)
	}
}
