package gallery

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
)

func makeTinyPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 120, G: 200, B: 80, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestGalleryP3MutationsCollectionsGCAndR2State(t *testing.T) {
	t.Parallel()
	st, database, imagesDir := openTestGalleryStore(t)
	cfg := database.Config()
	ctx := context.Background()
	pngBytes := makeTinyPNG(t, 8, 8)

	// 1. Import 2 images with duplicate filename dedupe
	idMap := make(map[string]string)
	records := []ImportRecord{
		stageTestImportRecord(t, cfg, "src-1", pngBytes, "pic.png", map[string]any{
			"id":              "img-1",
			"prompt":          "hello world",
			"size":            "1024x1024",
			"filename":        "pic.png",
			"model":           "gpt-image-1",
			"api_preset_name": "default",
			"favorite":        false,
		}),
		stageTestImportRecord(t, cfg, "src-2", pngBytes, "pic2.png", map[string]any{
			"id":              "img-2",
			"prompt":          "second",
			"size":            "512x512",
			"filename":        "pic2.png",
			"model":           "gpt-image-1",
			"api_preset_name": "default",
		}),
	}
	defer CleanupImportRecords(records)
	n, err := st.ImportGalleryEntries(ctx, records, idMap)
	if err != nil || n != 2 || idMap["src-1"] != "img-1" || idMap["src-2"] != "img-2" {
		t.Fatalf("ImportGalleryEntries=(%d,%v) idMap=%v", n, err, idMap)
	}

	// Verify filter_options updated accurately
	opts, err := st.GetGalleryFilterOptions(ctx)
	if err != nil || len(opts.Models) != 1 || len(opts.Sizes) != 2 {
		t.Fatalf("GetGalleryFilterOptions=%+v err=%v", opts, err)
	}

	// 2. Collections create, conflict, alias, add/reorder/restore
	alias := "hero"
	col, err := st.CreateGalleryCollection(ctx, "Favorites Album", &alias)
	if err != nil || col == nil {
		t.Fatalf("CreateGalleryCollection=%v", err)
	}
	if _, err := st.CreateGalleryCollection(ctx, "favorites album", nil); err != ErrCollectionNameConflict {
		t.Fatalf("expected ErrCollectionNameConflict, got %v", err)
	}
	added, _, err := st.AddGalleryCollectionItems(ctx, col.ID, []string{"img-1", "img-2"})
	if err != nil || added != 2 {
		t.Fatalf("AddGalleryCollectionItems=(%d,%v)", added, err)
	}
	if _, exists, valid, err := st.ReorderGalleryCollectionItems(ctx, col.ID, []string{"img-2", "img-1"}); err != nil || !exists || !valid {
		t.Fatalf("ReorderGalleryCollectionItems=(%v,%v,%v)", exists, valid, err)
	}
	if err := st.RestoreGalleryCollections(ctx, []ExportedCollection{
		{Name: "Favorites Album", AssetAlias: &alias, IsDefault: true, ImageIDs: []string{"src-1"}},
	}, idMap); err != nil {
		t.Fatalf("RestoreGalleryCollections: %v", err)
	}
	cols, err := st.ListGalleryCollections(ctx)
	if err != nil || len(cols) != 2 || cols[1].Name != "Favorites Album (1)" || cols[1].AssetAlias == nil || *cols[1].AssetAlias != "hero_1" {
		t.Fatalf("unexpected restored collections: %+v err=%v", cols, err)
	}

	// 3. Favorite & R2 count & Delete
	updated, err := st.UpdateGalleryFavorite(ctx, "img-1", true)
	if err != nil || updated == nil || !updated.Favorite {
		t.Fatalf("UpdateGalleryFavorite=(%+v,%v)", updated, err)
	}
	r2Count, err := st.CountGalleryR2SyncRows(ctx, "gallery/", false, "")
	if err != nil || r2Count != 2 {
		t.Fatalf("CountGalleryR2SyncRows=(%d,%v)", r2Count, err)
	}
	delCnt, delFiles, err := st.DeleteGalleryImage(ctx, "img-1")
	if err != nil || !delCnt || delFiles != 1 {
		t.Fatalf("DeleteGalleryImage=(%v,%d,%v)", delCnt, delFiles, err)
	}

	// 4. Orphan GC removes stale orphan files older than TTL
	orphanPath := filepath.Join(imagesDir, "orphan.png")
	_ = os.WriteFile(orphanPath, []byte("orphan"), 0o600)
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(orphanPath, oldTime, oldTime)
	gcStats, err := st.CleanupOrphanGalleryFiles(ctx, 300, 100, time.Now().UTC())
	if err != nil || gcStats.RemovedImages != 1 {
		t.Fatalf("CleanupOrphanGalleryFiles=%+v err=%v", gcStats, err)
	}

	// 5. Delete all cleans remaining DB and files
	tot, df, err := st.DeleteAllGalleryImages(ctx)
	if err != nil || tot != 1 || df != 1 {
		t.Fatalf("DeleteAllGalleryImages=(%d,%d,%v)", tot, df, err)
	}
	_ = cfg
}

func stageTestImportRecord(t *testing.T, cfg *config.Config, sourceID string, pngBytes []byte, filename string, entry map[string]any) ImportRecord {
	t.Helper()
	format, w, h, err := imaging.ImageDimensionMetadata(pngBytes, filename, 1<<20, 100_000_000)
	if err != nil {
		t.Fatalf("ImageDimensionMetadata(%s): %v", filename, err)
	}
	if format == "" {
		t.Fatalf("ImageDimensionMetadata(%s) returned no format", filename)
	}
	rec, err := StageImportRecord(cfg, sourceID, entry, filename, pngBytes, w, h)
	if err != nil {
		t.Fatalf("StageImportRecord(%s): %v", filename, err)
	}
	return rec
}
