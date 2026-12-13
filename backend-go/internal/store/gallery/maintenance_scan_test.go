package gallery

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// gcSeedEntry is one gallery_entries row for GC tests; thumb is the
// thumbnail_filename column value (nil = NULL column).
type gcSeedEntry struct {
	id       string
	filename string
	thumb    *string
}

func gcSeedRows(t *testing.T, database *db.DB, entries []gcSeedEntry) {
	t.Helper()
	nowStr := utils.UTCNow(time.Now().UTC())
	err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		for _, e := range entries {
			if _, err := conn.ExecContext(context.Background(),
				`INSERT INTO gallery_entries (id, prompt, size, filename, thumbnail_filename, created_at, bytes, favorite, sort_seq)
				 VALUES (?, 'gc-seed', '8x8', ?, ?, ?, 8, 0, (SELECT COALESCE(MAX(sort_seq), 0) + 1 FROM gallery_entries))`,
				e.id, e.filename, e.thumb, nowStr,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed gallery entries: %v", err)
	}
}

func gcWriteFileStale(t *testing.T, dir, name string, data []byte, staleAge time.Duration) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if staleAge > 0 {
		old := time.Now().Add(-staleAge)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}
}

func gcRequireFiles(t *testing.T, dir string, names []string, wantExist bool, label string) {
	t.Helper()
	for _, name := range names {
		_, err := os.Stat(filepath.Join(dir, name))
		if wantExist && err != nil {
			t.Fatalf("%s: %s should exist but is missing (%v)", label, name, err)
		}
		if !wantExist && err == nil {
			t.Fatalf("%s: %s should be deleted but still exists", label, name)
		}
	}
}

// TestCleanupOrphanGalleryFilesReachesTailOrphans covers the P1-3 regression:
// 500+ valid referenced files sit at the head of both directories (they sort
// before the orphans) and the batch budget is smaller than the valid block.
// One full cycle must still delete every tail orphan while keeping all valid
// files, including thumbnails only protected via the thumbnail_filename
// column or via derivation from a referenced source image.
func TestCleanupOrphanGalleryFilesReachesTailOrphans(t *testing.T) {
	t.Parallel()
	st, database, imagesDir := openTestGalleryStore(t)
	cfg := database.Config()
	thumbsDir := cfg.ThumbnailsDir
	ctx := context.Background()

	const (
		validCount  = 520
		orphanCount = 6
		staleAge    = 10 * time.Minute
	)
	pngBytes := makeTinyPNG(t, 8, 8)

	seed := make([]gcSeedEntry, 0, validCount+2)
	var seededThumbs []string
	for i := 0; i < validCount; i++ {
		name := "v-" + strings.Repeat("0", 3-len(strconv.Itoa(i))) + strconv.Itoa(i) + ".png"
		thumbName, ok := media.ThumbnailFilenameForImage(name)
		if !ok {
			t.Fatalf("ThumbnailFilenameForImage(%s)", name)
		}
		// Three special cases exercise the thumbnail protection paths:
		// v-006: single row, NULL column (derived protection only).
		// v-007: two rows, one with the column set (multi-row + column).
		// v-008: two rows, both NULL columns (multi-row + derived only).
		switch i {
		case 6:
			gcWriteFileStale(t, thumbsDir, thumbName, pngBytes, staleAge)
			seededThumbs = append(seededThumbs, thumbName)
			seed = append(seed, gcSeedEntry{id: "img-v006", filename: name})
			continue
		case 7:
			gcWriteFileStale(t, thumbsDir, thumbName, pngBytes, staleAge)
			seededThumbs = append(seededThumbs, thumbName)
			thumb := thumbName
			seed = append(seed,
				gcSeedEntry{id: "img-v007a", filename: name, thumb: &thumb},
				gcSeedEntry{id: "img-v007b", filename: name},
			)
			continue
		case 8:
			gcWriteFileStale(t, thumbsDir, thumbName, pngBytes, staleAge)
			seededThumbs = append(seededThumbs, thumbName)
			seed = append(seed,
				gcSeedEntry{id: "img-v008a", filename: name},
				gcSeedEntry{id: "img-v008b", filename: name},
			)
			continue
		}
		if i%10 == 0 {
			gcWriteFileStale(t, thumbsDir, thumbName, pngBytes, 0)
			seededThumbs = append(seededThumbs, thumbName)
			thumb := thumbName
			seed = append(seed, gcSeedEntry{id: "img-v" + strconv.Itoa(i), filename: name, thumb: &thumb})
			continue
		}
		seed = append(seed, gcSeedEntry{id: "img-v" + strconv.Itoa(i), filename: name})
	}
	gcSeedRows(t, database, seed)
	for i := 0; i < validCount; i++ {
		name := "v-" + strings.Repeat("0", 3-len(strconv.Itoa(i))) + strconv.Itoa(i) + ".png"
		gcWriteFileStale(t, imagesDir, name, pngBytes, 0)
	}

	// Orphans at both ends of each directory: head names sort before the
	// valid block, tail names after it. The pre-fix budget restarted at the
	// top of a sorted listing, so tail orphans survived every cycle.
	var orphanImages, orphanThumbs []string
	for i := 0; i < orphanCount; i++ {
		orphanImages = append(orphanImages, "w-orphan-"+strconv.Itoa(i)+".png")
		orphanThumbs = append(orphanThumbs, "w-othumb-"+strconv.Itoa(i)+".webp")
	}
	orphanImages = append(orphanImages, "a-orphan-0.png", "a-orphan-1.png")
	orphanThumbs = append(orphanThumbs, "a-othumb-0.webp")
	for _, name := range orphanImages {
		gcWriteFileStale(t, imagesDir, name, []byte("orphan"), staleAge)
	}
	for _, name := range orphanThumbs {
		gcWriteFileStale(t, thumbsDir, name, pngBytes, staleAge)
	}

	stats, err := st.CleanupOrphanGalleryFiles(ctx, 300, 100, time.Now().UTC())
	if err != nil {
		t.Fatalf("CleanupOrphanGalleryFiles: %v", err)
	}
	if stats.RemovedImages != len(orphanImages) || stats.RemovedThumbnails != len(orphanThumbs) || stats.Failed != 0 {
		t.Fatalf("stats=%+v, want %d images and %d thumbnails removed, 0 failed", stats, len(orphanImages), len(orphanThumbs))
	}
	if wantScanned := validCount + len(orphanImages) + len(seededThumbs) + len(orphanThumbs); stats.Scanned != wantScanned {
		t.Fatalf("Scanned=%d, want %d", stats.Scanned, wantScanned)
	}

	var validImages []string
	for i := 0; i < validCount; i++ {
		name := "v-" + strings.Repeat("0", 3-len(strconv.Itoa(i))) + strconv.Itoa(i) + ".png"
		validImages = append(validImages, name)
	}
	gcRequireFiles(t, imagesDir, validImages, true, "valid images")
	gcRequireFiles(t, thumbsDir, seededThumbs, true, "valid thumbnails")
	gcRequireFiles(t, imagesDir, orphanImages, false, "orphan images")
	gcRequireFiles(t, thumbsDir, orphanThumbs, false, "orphan thumbnails")
}

// TestCleanupOrphanGalleryFilesCancelKeepsFiles verifies a cancelled cycle
// deletes nothing and reports no error.
func TestCleanupOrphanGalleryFilesCancelKeepsFiles(t *testing.T) {
	t.Parallel()
	st, database, imagesDir := openTestGalleryStore(t)
	cfg := database.Config()
	pngBytes := makeTinyPNG(t, 8, 8)

	gcSeedRows(t, database, []gcSeedEntry{{id: "img-keep", filename: "keep.png"}})
	gcWriteFileStale(t, imagesDir, "keep.png", pngBytes, 0)
	thumbName, _ := media.ThumbnailFilenameForImage("keep.png")
	gcWriteFileStale(t, cfg.ThumbnailsDir, thumbName, pngBytes, 0)
	gcWriteFileStale(t, imagesDir, "orphan.png", []byte("orphan"), 10*time.Minute)
	gcWriteFileStale(t, cfg.ThumbnailsDir, "orphan-thumb.webp", pngBytes, 10*time.Minute)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	stats, err := st.CleanupOrphanGalleryFiles(cancelled, 300, 10, time.Now().UTC())
	if err != nil {
		t.Fatalf("CleanupOrphanGalleryFiles on cancelled ctx: %v", err)
	}
	if stats.Scanned != 0 || stats.RemovedImages != 0 || stats.RemovedThumbnails != 0 {
		t.Fatalf("cancelled cycle touched files: %+v", stats)
	}
	gcRequireFiles(t, imagesDir, []string{"keep.png", "orphan.png"}, true, "cancelled images")
	gcRequireFiles(t, cfg.ThumbnailsDir, []string{thumbName, "orphan-thumb.webp"}, true, "cancelled thumbnails")
}

// TestCleanupOrphanGalleryFilesGateObserveOnly verifies that a closed
// deletion gate keeps every file while the scan still runs.
func TestCleanupOrphanGalleryFilesGateObserveOnly(t *testing.T) {
	t.Parallel()
	st, database, imagesDir := openTestGalleryStore(t)
	cfg := database.Config()
	ctx := context.Background()
	pngBytes := makeTinyPNG(t, 8, 8)

	gcSeedRows(t, database, []gcSeedEntry{{id: "img-keep", filename: "keep.png"}})
	gcWriteFileStale(t, imagesDir, "keep.png", pngBytes, 0)
	gcWriteFileStale(t, imagesDir, "orphan.png", []byte("orphan"), 10*time.Minute)
	gcWriteFileStale(t, cfg.ThumbnailsDir, "orphan-thumb.webp", pngBytes, 10*time.Minute)

	stats, err := st.CleanupOrphanGalleryFilesWithGate(ctx, 300, 10, time.Now().UTC(), func() bool { return false })
	if err != nil {
		t.Fatalf("CleanupOrphanGalleryFilesWithGate: %v", err)
	}
	if stats.Scanned != 3 || stats.RemovedImages != 0 || stats.RemovedThumbnails != 0 || stats.Failed != 0 {
		t.Fatalf("observe-only stats=%+v, want scanned=3, nothing removed", stats)
	}
	gcRequireFiles(t, imagesDir, []string{"keep.png", "orphan.png"}, true, "observe-only images")
	gcRequireFiles(t, cfg.ThumbnailsDir, []string{"orphan-thumb.webp"}, true, "observe-only thumbnails")
}

// TestGCScanPassStopsAtDeadline verifies the per-cycle time budget stops a
// pass before any work when already exhausted.
func TestGCScanPassStopsAtDeadline(t *testing.T) {
	t.Parallel()
	st, database, imagesDir := openTestGalleryStore(t)
	ctx := context.Background()
	pngBytes := makeTinyPNG(t, 8, 8)

	gcSeedRows(t, database, []gcSeedEntry{{id: "img-keep", filename: "keep.png"}})
	gcWriteFileStale(t, imagesDir, "keep.png", pngBytes, 0)
	gcWriteFileStale(t, imagesDir, "orphan.png", []byte("orphan"), 10*time.Minute)

	resolved, ok := media.ResolveSafeDir(imagesDir)
	if !ok {
		t.Fatal("ResolveSafeDir failed")
	}
	plan := gcScanPlan{
		resolvedDir: resolved,
		kind:        gcScanImages,
		cutoff:      time.Now().Add(-300 * time.Second),
		batchSize:   2,
		deadline:    time.Now().Add(-time.Second),
	}
	var stats OrphanGCStats
	if err := st.gcScanPass(ctx, plan, &stats); err != nil {
		t.Fatalf("gcScanPass: %v", err)
	}
	if stats.Scanned != 0 || stats.RemovedImages != 0 {
		t.Fatalf("expired deadline did work: %+v", stats)
	}
	gcRequireFiles(t, imagesDir, []string{"keep.png", "orphan.png"}, true, "deadline images")
}

// TestGCScanPassSameDirYieldsWebPToThumbnails covers directories where images
// and thumbnails coincide: the images pass must not touch .webp files, and the
// thumbnails pass must keep referenced gallery images plus derived thumbnails
// while deleting unreferenced ones.
func TestGCScanPassSameDirYieldsWebPToThumbnails(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	sharedDir := filepath.Join(tmp, "shared")
	for _, dir := range []string{sharedDir} {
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
			return sharedDir, true
		case "THUMBNAILS_DIR":
			return sharedDir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.ResolvedImagesDir != cfg.ResolvedThumbnailsDir {
		t.Fatalf("expected shared resolved dir, got %s vs %s", cfg.ResolvedImagesDir, cfg.ResolvedThumbnailsDir)
	}
	database, err := db.Open(config.NewStore(cfg), observability.NewMetricsStore(100), slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatalf("HandshakeSchema: %v", err)
	}
	st := NewStore(database)
	ctx := context.Background()
	pngBytes := makeTinyPNG(t, 8, 8)

	keepThumb, _ := media.ThumbnailFilenameForImage("keep.png")
	keepWebPThumb, _ := media.ThumbnailFilenameForImage("keepwebp.webp")
	stale := 10 * time.Minute

	// Referenced .png image, referenced .webp gallery image, and the derived
	// thumbnail of the .webp image (column set).
	gcSeedRows(t, database, []gcSeedEntry{
		{id: "img-keep", filename: "keep.png"},
		{id: "img-keepwebp", filename: "keepwebp.webp", thumb: strPtr(keepWebPThumb)},
	})
	gcWriteFileStale(t, sharedDir, "keep.png", pngBytes, 0)
	gcWriteFileStale(t, sharedDir, "keepwebp.webp", pngBytes, 0)
	// Derived thumbnail of the referenced .webp image, column set.
	gcWriteFileStale(t, sharedDir, keepWebPThumb, pngBytes, 0)
	// Derived thumbnail of the referenced .png image with a NULL column:
	// only the derivation lookup protects it.
	gcWriteFileStale(t, sharedDir, keepThumb, pngBytes, stale)
	// Unreferenced files in both shapes.
	gcWriteFileStale(t, sharedDir, "orphan.png", []byte("orphan"), stale)
	gcWriteFileStale(t, sharedDir, "deadwebp.webp", pngBytes, stale)
	orphanThumb, _ := media.ThumbnailFilenameForImage("orphansource.png")
	gcWriteFileStale(t, sharedDir, orphanThumb, pngBytes, stale)

	stats, err := st.CleanupOrphanGalleryFiles(ctx, 300, 10, time.Now().UTC())
	if err != nil {
		t.Fatalf("CleanupOrphanGalleryFiles: %v", err)
	}
	if stats.RemovedImages != 1 || stats.RemovedThumbnails != 2 || stats.Failed != 0 {
		t.Fatalf("stats=%+v, want 1 image + 2 thumbnails removed", stats)
	}
	gcRequireFiles(t, sharedDir, []string{"keep.png", "keepwebp.webp", keepThumb, keepWebPThumb}, true, "same-dir keep")
	gcRequireFiles(t, sharedDir, []string{"orphan.png", "deadwebp.webp", orphanThumb}, false, "same-dir orphans")
}

func strPtr(s string) *string { return &s }
