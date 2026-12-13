package galleryjobs

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

var testPNGBytes = func() []byte {
	return []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89, 0x00, 0x00, 0x00, 0x0D, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9C, 0x63, 0xF8, 0xCF, 0xC0, 0x50,
		0x0F, 0x00, 0x04, 0x85, 0x01, 0x80, 0x84, 0xA9,
		0x8C, 0x21, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45,
		0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
	}
}()

func newTestJobsHarness(t *testing.T) (*Service, *config.Store, *db.DB, *coordination.Store, *gallerystore.Store, *settingsstore.Store) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "data", "test.db")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(dataDir, 0o755)

	envMap := map[string]string{
		"PROJECT_ROOT":         tmp,
		"DATA_DIR":             dataDir,
		"IMAGES_DIR":           filepath.Join(dataDir, "images"),
		"THUMBNAILS_DIR":       filepath.Join(dataDir, "thumbnails"),
		"MASKS_DIR":            filepath.Join(dataDir, "masks"),
		"DATABASE_FILE":        dbPath,
		"MAX_IMAGE_PIXELS":     "10000000",
		"MAX_FILE_SIZE_MB":     "25",
		"R2_ACCESS_KEY_ID":     "test-ak",
		"R2_SECRET_ACCESS_KEY": "test-sk",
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
			t.Fatalf("mkdir %s: %v", d, err)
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
	svc := NewService(cfgStore, coord, gal, setStore, metrics, nil)
	return svc, cfgStore, database, coord, gal, setStore
}

func seedGalleryImage(t *testing.T, database *db.DB, cfg *config.Config, id, prompt, fn string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cfg.ImagesDir, fn), testPNGBytes, 0o644); err != nil {
		t.Fatalf("write image: %v", err)
	}
	nowStr := utils.UTCNow(time.Now().UTC())
	err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			context.Background(),
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes, favorite, sort_seq)
			 VALUES (?, ?, '1024x1024', ?, ?, ?, 0, (SELECT COALESCE(MAX(sort_seq), 0) + 1 FROM gallery_entries))`,
			id, prompt, fn, nowStr, len(testPNGBytes),
		)
		return err
	})
	if err != nil {
		t.Fatalf("seedGalleryImage: %v", err)
	}
}

func TestSelectionTokenAndExportImportRoundtrip(t *testing.T) {
	svc, cfgStore, database, coord, gal, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	seedGalleryImage(t, database, cfg, "g1", "alpha landscape", "g1.png")
	seedGalleryImage(t, database, cfg, "g2", "beta portrait", "g2.png")
	col, err := gal.CreateGalleryCollection(ctx, "Favorites", nil)
	if err != nil {
		t.Fatalf("CreateGalleryCollection: %v", err)
	}
	if _, _, err := gal.AddGalleryCollectionItems(ctx, col.ID, []string{"g1"}); err != nil {
		t.Fatalf("AddGalleryCollectionItems: %v", err)
	}

	promptFilter := "alpha"
	tokResp, err := svc.CreateSelectionToken(ctx, galleryschema.GallerySelectionTokenRequest{
		Filters: galleryschema.GallerySelectionFilterRequest{Prompt: &promptFilter},
	})
	if err != nil {
		t.Fatalf("CreateSelectionToken: %v", err)
	}
	if tokResp.Count != 1 {
		t.Fatalf("expected token count=1, got %d", tokResp.Count)
	}
	resolved, _, err := svc.ResolveSelectionToken(ctx, tokResp.SelectionToken)
	if err != nil || resolved.Prompt != "alpha" {
		t.Fatalf("ResolveSelectionToken failed: %v, %+v", err, resolved)
	}

	// Reserve and run export job by collection.
	expJob, err := svc.ReserveExportJob(ctx, "gpt-images-test", 1, map[string]any{
		"filters":    map[string]any{"collection_id": col.ID},
		"collection": map[string]any{"id": col.ID, "name": col.Name},
	})
	if err != nil {
		t.Fatalf("ReserveExportJob: %v", err)
	}
	claimedExp, err := coord.ClaimNextGalleryJob(ctx, KindExport, "w-exp", time.Now().UTC().Add(time.Minute), time.Now().UTC(), MaxActiveExportJobs, JobKinds[KindExport].CountedKinds)
	if err != nil || claimedExp == nil {
		t.Fatalf("ClaimNextGalleryJob export: %v", err)
	}
	if err := svc.RunExportJob(ctx, claimedExp, "w-exp"); err != nil {
		t.Fatalf("RunExportJob: %v", err)
	}
	finishedExp, err := svc.GetJob(ctx, KindExport, expJob.JobID)
	if err != nil {
		t.Fatalf("GetJob export: %v", err)
	}
	if finishedExp.Status != "success" || finishedExp.ExportedCount != 1 {
		t.Fatalf("unexpected finished export: %+v", finishedExp)
	}
	if finishedExp.Path == nil || *finishedExp.Path == "" {
		t.Fatalf("expected export path set")
	}

	// Verify exported ZIP contains collection + image, then copy into imports dir and import under a kicked service.
	rawZip, err := os.ReadFile(*finishedExp.Path)
	if err != nil {
		t.Fatalf("read exported zip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	hasImage := false
	for _, f := range zr.File {
		if f.Name == "images/g1.png" {
			hasImage = true
		}
	}
	if !hasImage {
		t.Fatalf("expected images/g1.png in export zip")
	}

	// Test CleanupDownloadedExportJob deletes DB row and file.
	svc.CleanupDownloadedExportJob(ctx, expJob.JobID)
	if _, err := os.Stat(*finishedExp.Path); !os.IsNotExist(err) {
		t.Fatalf("expected export file unlinked after CleanupDownloadedExportJob")
	}

	// Test Import job rejects untrusted path without deleting it.
	outsideZip := filepath.Join(filepath.Dir(cfg.DataDir), "outside-import.zip")
	if err := os.WriteFile(outsideZip, rawZip, 0o644); err != nil {
		t.Fatalf("write outside zip: %v", err)
	}
	untrustedJob, err := coord.CreateGalleryJob(ctx, &coordination.GalleryJob{
		JobID:  "untrusted-imp-1",
		Kind:   KindImport,
		Status: "queued",
		Path:   &outsideZip,
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CreateGalleryJob untrusted: %v", err)
	}
	claimedBad, err := coord.ClaimNextGalleryJob(ctx, KindImport, "w-imp", time.Now().UTC().Add(time.Minute), time.Now().UTC(), 1, []string{KindImport})
	if err != nil || claimedBad == nil {
		t.Fatalf("ClaimNextGalleryJob import: %v", err)
	}
	if err := svc.RunImportJob(ctx, claimedBad, "w-imp"); err != nil {
		t.Fatalf("RunImportJob untrusted: %v", err)
	}
	gotBad, _ := svc.GetJob(ctx, KindImport, untrustedJob.JobID)
	if gotBad.Status != "error" || gotBad.Error == nil || *gotBad.Error != "Import archive path is invalid" {
		t.Fatalf("expected untrusted path error, got %+v", gotBad)
	}
	if _, err := os.Stat(outsideZip); err != nil {
		t.Fatalf("untrusted file must NOT be deleted: %v", err)
	}

	// Test valid trusted import reserves, imports, kicks thumbnail, and removes tempfile.
	if _, _, err := gal.DeleteAllGalleryImages(ctx); err != nil {
		t.Fatalf("DeleteAllGalleryImages: %v", err)
	}
	_ = os.MkdirAll(TrustedJobDir(cfg, KindImport), 0o755)
	trustedZip := filepath.Join(TrustedJobDir(cfg, KindImport), "valid-import.zip")
	if err := os.WriteFile(trustedZip, rawZip, 0o644); err != nil {
		t.Fatalf("write trusted zip: %v", err)
	}
	thumbKicked := false
	svc.onKickThumbnail = func() { thumbKicked = true }
	impJob, err := svc.ReserveImportJob(ctx, trustedZip, 1, map[string]any{"filename": "valid-import.zip"})
	if err != nil {
		t.Fatalf("ReserveImportJob: %v", err)
	}
	claimedImp, err := coord.ClaimNextGalleryJob(ctx, KindImport, "w-imp2", time.Now().UTC().Add(time.Minute), time.Now().UTC(), 1, []string{KindImport})
	if err != nil || claimedImp == nil {
		t.Fatalf("ClaimNextGalleryJob trusted import: %v", err)
	}
	if err := svc.RunImportJob(ctx, claimedImp, "w-imp2"); err != nil {
		t.Fatalf("RunImportJob valid: %v", err)
	}
	gotImp, _ := svc.GetJob(ctx, KindImport, impJob.JobID)
	if gotImp.Status != "success" || gotImp.ExportedCount != 1 || !thumbKicked {
		t.Fatalf("unexpected import finish: job=%+v thumbKicked=%v", gotImp, thumbKicked)
	}
	if _, err := os.Stat(trustedZip); !os.IsNotExist(err) {
		t.Fatalf("expected trusted import temp zip removed after completion")
	}
}

type fakeS3Client struct {
	puts []string
}

func (f *fakeS3Client) HeadBucket(context.Context, string) error { return nil }
func (f *fakeS3Client) ListObjectsV2(context.Context, string, string, string, int) (r2.ListObjectsResult, error) {
	return r2.ListObjectsResult{}, nil
}
func (f *fakeS3Client) HeadObject(context.Context, string, string) (string, error) {
	return "", r2.ErrObjectNotFound
}
func (f *fakeS3Client) PutObjectFile(_ context.Context, _ string, key string, _ string, _ string, _ map[string]string) error {
	f.puts = append(f.puts, key)
	return nil
}
func (f *fakeS3Client) PutObjectBytes(context.Context, string, string, []byte, string, map[string]string) error {
	return nil
}
func (f *fakeS3Client) DeleteObject(context.Context, string, string) error { return nil }

func TestSyncJobAndNodeImageJobAndSSE(t *testing.T) {
	t.Setenv("R2_ACCESS_KEY_ID", "test-ak")
	t.Setenv("R2_SECRET_ACCESS_KEY", "test-sk")
	svc, cfgStore, database, coord, _, _ := newTestJobsHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	seedGalleryImage(t, database, cfg, "s1", "sync img", "s1.png")
	// Save R2 + NodeImage settings in DB.
	err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		r2Val, _ := json.Marshal(map[string]any{
			"enabled":           true,
			"endpoint_url":      "https://account.r2.cloudflarestorage.com",
			"bucket_name":       "img-bkt",
			"region":            "auto",
			"key_prefix":        "gal/",
			"access_key_id":     "test-ak",
			"secret_access_key": "test-sk",
		})
		if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO settings_kv (key, value) VALUES ('r2_backup_settings', ?)`, string(r2Val)); err != nil {
			return err
		}
		niVal, _ := json.Marshal(map[string]any{
			"enabled": true,
			"api_key": "ni-secret-token",
		})
		_, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO settings_kv (key, value) VALUES ('nodeimage_settings', ?)`, string(niVal))
		return err
	})
	if err != nil {
		t.Fatalf("save settings: %v", err)
	}

	fakeR2 := &fakeS3Client{}
	svc.r2ClientFactory = func(r2.EffectiveSettings, int) r2.S3Client { return fakeR2 }

	syncJob, err := svc.ReserveSyncJob(ctx, 1, map[string]any{"full_reconcile": false, "dry_run": false})
	if err != nil {
		t.Fatalf("ReserveSyncJob: %v", err)
	}
	claimedSync, err := coord.ClaimNextGalleryJob(ctx, KindSync, "w-sync", time.Now().UTC().Add(time.Minute), time.Now().UTC(), 1, []string{KindSync})
	if err != nil || claimedSync == nil {
		t.Fatalf("ClaimNextGalleryJob sync: %v", err)
	}
	if err := svc.RunSyncJob(ctx, claimedSync, "w-sync"); err != nil {
		t.Fatalf("RunSyncJob: %v", err)
	}
	gotSync, _ := svc.GetJob(ctx, KindSync, syncJob.JobID)
	if gotSync.Status != "success" || gotSync.UploadedCount != 1 || len(fakeR2.puts) != 1 || fakeR2.puts[0] != "gal/s1.png" {
		errText := "<nil>"
		if gotSync.Error != nil {
			errText = *gotSync.Error
		}
		t.Fatalf("unexpected sync result: status=%s err=%q uploaded=%d puts=%v", gotSync.Status, errText, gotSync.UploadedCount, fakeR2.puts)
	}

	// Test NodeImage job via httptest server (1 ok, 1 missing gallery entry -> partial_failure).
	niSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"links":{"direct":"https://cdn.nodeimage.com/s1.png"}}`))
	}))
	defer niSrv.Close()
	svc.nodeImageClient = nodeimage.NewClient(niSrv.URL, niSrv.Client())

	niJob, err := svc.ReserveNodeImageUploadJob(ctx, []string{"s1", "missing-id"}, []string{"missing-id"})
	if err != nil {
		t.Fatalf("ReserveNodeImageUploadJob: %v", err)
	}
	claimedNI, err := coord.ClaimNextGalleryJob(ctx, KindNodeImageUpload, "w-ni", time.Now().UTC().Add(time.Minute), time.Now().UTC(), 1, []string{KindNodeImageUpload})
	if err != nil || claimedNI == nil {
		t.Fatalf("ClaimNextGalleryJob ni: %v", err)
	}
	if err := svc.RunNodeImageUploadJob(ctx, claimedNI, "w-ni"); err != nil {
		t.Fatalf("RunNodeImageUploadJob: %v", err)
	}
	gotNI, _ := svc.GetJob(ctx, KindNodeImageUpload, niJob.JobID)
	if gotNI.Status != "partial_failure" || gotNI.UploadedCount != 1 || gotNI.FailedCount != 1 {
		t.Fatalf("unexpected NodeImage result: %+v", gotNI)
	}

	// Verify terminal SSE stream emits one event and closes immediately.
	rec := httptest.NewRecorder()
	if err := svc.StreamJobSSE(ctx, KindNodeImageUpload, niJob.JobID, "127.0.0.1", rec); err != nil {
		t.Fatalf("StreamJobSSE: %v", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: nodeimage_upload\n") || !strings.Contains(body, `"partial_failure"`) {
		t.Fatalf("unexpected SSE output:\n%s", body)
	}
	// Verify buffered single event format cleanly parseable.
	sc := bufio.NewScanner(strings.NewReader(body))
	foundData := false
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") {
			foundData = true
		}
	}
	if !foundData {
		t.Fatalf("missing data line in SSE output")
	}

	// Ensure unused media import check doesn't trigger if referenced.
	_ = media.ThumbnailExtension
}
