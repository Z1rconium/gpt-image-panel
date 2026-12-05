package gallerymaintenance

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/thumbnails"
)

var tinyPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x04, 0x00, 0x00, 0x00, 0x04,
	0x08, 0x06, 0x00, 0x00, 0x00, 0xA9, 0xF1, 0x9E,
	0x7E, 0x00, 0x00, 0x00, 0x12, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9C, 0x63, 0xF8, 0xCF, 0xC0, 0xF0,
	0x1F, 0x84, 0x19, 0x60, 0x0C, 0x00, 0x41, 0x08,
	0x04, 0x01, 0x75, 0xC5, 0x8D, 0xAE, 0x00, 0x00,
	0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE, 0x42,
	0x60, 0x82,
}

func newTestMaintHarness(t *testing.T) (*Service, *config.Store, *db.DB, *coordination.Store, *gallerystore.Store, *thumbnails.Store) {
	t.Helper()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	dbPath := filepath.Join(dataDir, "test.db")
	_ = os.MkdirAll(dataDir, 0o755)

	envMap := map[string]string{
		"PROJECT_ROOT":              tmp,
		"DATA_DIR":                  dataDir,
		"IMAGES_DIR":                filepath.Join(dataDir, "images"),
		"THUMBNAILS_DIR":            filepath.Join(dataDir, "thumbnails"),
		"MASKS_DIR":                 filepath.Join(dataDir, "masks"),
		"DATABASE_FILE":             dbPath,
		"THUMBNAIL_MAX_SIDE":        "64",
		"THUMBNAIL_CPU_CONCURRENCY": "2",
		"MAX_IMAGE_PIXELS":          "10000000",
		"MAX_FILE_SIZE_MB":          "25",
	}
	cfg, err := config.Load(func(k string) (string, bool) {
		v, ok := envMap[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	for _, d := range []string{cfg.DataDir, cfg.ImagesDir, cfg.ThumbnailsDir, cfg.MasksDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(64)
	database, err := db.Open(cfgStore, metrics, nil)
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

	coord := coordination.NewStore(database)
	gal := gallerystore.NewStore(database)
	setStore := settingsstore.NewStore(database, cfgStore)
	thumbs := thumbnails.NewStore(database, cfgStore)
	jobs := galleryjobs.NewService(cfgStore, coord, gal, setStore, metrics, nil)
	svc := NewService(cfgStore, coord, gal, setStore, thumbs, jobs, metrics, nil)
	return svc, cfgStore, database, coord, gal, thumbs
}

func insertEntryAndWriteFile(t *testing.T, database *db.DB, imagesDir, id, fn string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(imagesDir, fn), data, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	nowStr := utils.UTCNow(time.Now().UTC())
	err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			context.Background(),
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes, favorite, sort_seq)
			 VALUES (?, 'test', '64x64', ?, ?, ?, 0, (SELECT COALESCE(MAX(sort_seq), 0) + 1 FROM gallery_entries))`,
			id, fn, nowStr, len(data),
		)
		return err
	})
	if err != nil {
		t.Fatalf("insert gallery_entry: %v", err)
	}
}

func TestThumbnailDispatcherRasterAndSVG(t *testing.T) {
	svc, cfgStore, database, _, gal, thumbs := newTestMaintHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	insertEntryAndWriteFile(t, database, cfg.ImagesDir, "raster-1", "raster-1.png", tinyPNG)
	svgData := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="128" height="64"><rect width="128" height="64" fill="#ff0000"/></svg>`)
	insertEntryAndWriteFile(t, database, cfg.ImagesDir, "svg-1", "svg-1.svg", svgData)

	now := time.Now().UTC()
	if _, err := thumbs.Enqueue(ctx, "raster-1.png", false, now); err != nil {
		t.Fatalf("Enqueue raster-1: %v", err)
	}
	if _, err := thumbs.Enqueue(ctx, "svg-1.svg", false, now); err != nil {
		t.Fatalf("Enqueue svg-1: %v", err)
	}

	// Run dispatcher briefly with cancellation once both thumbnails exist.
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- svc.RunThumbnailDispatcher(runCtx, "w-thumb-test")
	}()
	svc.KickThumbnail()

	rasterThumb, _ := media.ThumbnailFilenameForImage("raster-1.png")
	svgThumb, _ := media.ThumbnailFilenameForImage("svg-1.svg")
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		p1, ok1 := media.SafeThumbnailPath(cfg.ThumbnailsDir, rasterThumb)
		p2, ok2 := media.SafeThumbnailPath(cfg.ThumbnailsDir, svgThumb)
		_, err1 := os.Stat(p1)
		_, err2 := os.Stat(p2)
		if ok1 && ok2 && err1 == nil && err2 == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	<-doneCh

	e1, err := gal.GetGalleryEntry(ctx, "raster-1")
	if err != nil || e1 == nil || e1.ThumbnailFilename == nil || *e1.ThumbnailFilename != rasterThumb {
		t.Fatalf("expected raster thumbnail persisted, got %+v err=%v", e1, err)
	}
	e2, err := gal.GetGalleryEntry(ctx, "svg-1")
	if err != nil || e2 == nil || e2.ThumbnailFilename == nil || *e2.ThumbnailFilename != svgThumb {
		t.Fatalf("expected svg thumbnail persisted, got %+v err=%v", e2, err)
	}
}

func TestCleanupGalleryJobsOnceAndOrphanFiles(t *testing.T) {
	svc, cfgStore, _, coord, _, _ := newTestMaintHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	exportsDir := galleryjobs.TrustedJobDir(cfg, galleryjobs.KindExport)
	if err := os.MkdirAll(exportsDir, 0o755); err != nil {
		t.Fatalf("mkdir exports: %v", err)
	}
	trackedZip := filepath.Join(exportsDir, "tracked-exp.zip")
	orphanZip := filepath.Join(exportsDir, "orphan-exp.zip")
	staleZip := filepath.Join(exportsDir, "stale-exp.zip")
	for _, p := range []string{trackedZip, orphanZip, staleZip} {
		if err := os.WriteFile(p, []byte("zip"), 0o644); err != nil {
			t.Fatalf("write zip: %v", err)
		}
	}

	now := time.Now().UTC()
	staleAt := utils.UTCNow(now.Add(-2 * time.Hour))
	_, err := coord.CreateGalleryJob(ctx, &coordination.GalleryJob{
		JobID: "tracked-exp", Kind: galleryjobs.KindExport, Status: "success", Path: &trackedZip,
		CreatedAt: utils.UTCNow(now), UpdatedAt: utils.UTCNow(now),
	}, now)
	if err != nil {
		t.Fatalf("create tracked job: %v", err)
	}
	_, err = coord.CreateGalleryJob(ctx, &coordination.GalleryJob{
		JobID: "stale-exp", Kind: galleryjobs.KindExport, Status: "success", Path: &staleZip,
		CreatedAt: staleAt, UpdatedAt: staleAt,
	}, now)
	if err != nil {
		t.Fatalf("create stale job: %v", err)
	}

	if err := svc.CleanupGalleryJobsOnce(ctx); err != nil {
		t.Fatalf("CleanupGalleryJobsOnce: %v", err)
	}
	if _, err := os.Stat(trackedZip); err != nil {
		t.Fatalf("tracked export zip should remain: %v", err)
	}
	if _, err := os.Stat(orphanZip); !os.IsNotExist(err) {
		t.Fatalf("orphan export zip should be removed")
	}
	if _, err := os.Stat(staleZip); !os.IsNotExist(err) {
		t.Fatalf("stale export zip should be removed")
	}
}

func TestThumbnailClaimJobsDistinctOwnersAndSingleInstanceFastPath(t *testing.T) {
	svc, cfgStore, database, coord, _, thumbs := newTestMaintHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	insertEntryAndWriteFile(t, database, cfg.ImagesDir, "id-b1", "b1.png", tinyPNG)
	insertEntryAndWriteFile(t, database, cfg.ImagesDir, "id-b2", "b2.png", tinyPNG)
	now := time.Now().UTC()
	if _, err := thumbs.Enqueue(ctx, "b1.png", true, now); err != nil {
		t.Fatal(err)
	}
	if _, err := thumbs.Enqueue(ctx, "b2.png", true, now.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	claimed, err := thumbs.ClaimJobs(ctx, "thumbnail:w1:corr", 4, now.Add(time.Minute), now)
	if err != nil {
		t.Fatalf("ClaimJobs: %v", err)
	}
	if len(claimed) != 2 {
		t.Fatalf("ClaimJobs len=%d want 2", len(claimed))
	}
	if claimed[0].LeaseOwner == nil || claimed[1].LeaseOwner == nil || *claimed[0].LeaseOwner == *claimed[1].LeaseOwner {
		t.Fatalf("expected distinct per-job lease owners, got %+v and %+v", claimed[0].LeaseOwner, claimed[1].LeaseOwner)
	}

	// Single-instance topology skips background_leases CPU slot transactions.
	topo := ssefeed.NewInstanceTopology("w1", ssefeed.DefaultPeerHeartbeatWindow)
	if single, err := topo.Refresh(ctx, coord, now); err != nil || !single {
		t.Fatalf("topo.Refresh single=%v err=%v", single, err)
	}
	WithTopology(topo)(svc)
	if err := svc.processThumbnailJob(ctx, claimed[0].Filename, *claimed[0].LeaseOwner); err != nil {
		t.Fatalf("processThumbnailJob b1: %v", err)
	}
	var slotCount int
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM background_leases WHERE name LIKE 'thumbnail_cpu:%'`).Scan(&slotCount)
	}); err != nil {
		t.Fatal(err)
	}
	if slotCount != 0 {
		t.Fatalf("expected 0 thumbnail_cpu lease rows in single-instance mode, got %d", slotCount)
	}
}
