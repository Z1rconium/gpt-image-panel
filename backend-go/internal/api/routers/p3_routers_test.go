package routers

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

var routerTestPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
	0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x02,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x72, 0xB6, 0x0D,
	0x24, 0x00, 0x00, 0x00, 0x10, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9C, 0x63, 0xF8, 0xCF, 0xC0, 0xF0,
	0x1F, 0x00, 0x05, 0x00, 0x01, 0x04, 0xFE, 0xB7,
	0x53, 0x79, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45,
	0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
}

func newP3RouterHarness(t *testing.T) (*config.Store, *db.DB, *coordination.Store, *gallerystore.Store, *settingsstore.Store, *galleryjobs.Service) {
	t.Helper()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	dbPath := filepath.Join(dataDir, "test.db")
	_ = os.MkdirAll(dataDir, 0o755)

	env := map[string]string{
		"PROJECT_ROOT":     tmp,
		"DATA_DIR":         dataDir,
		"IMAGES_DIR":       filepath.Join(dataDir, "images"),
		"THUMBNAILS_DIR":   filepath.Join(dataDir, "thumbnails"),
		"MASKS_DIR":        filepath.Join(dataDir, "masks"),
		"DATABASE_FILE":    dbPath,
		"MAX_IMAGE_PIXELS": "10000000",
		"MAX_FILE_SIZE_MB": "25",
	}
	cfg, err := config.Load(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{cfg.DataDir, cfg.ImagesDir, cfg.ThumbnailsDir, cfg.MasksDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(64)
	database, err := db.Open(cfgStore, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = database.HandshakeSchema(context.Background())

	coord := coordination.NewStore(database)
	gal := gallerystore.NewStore(database)
	setStore := settingsstore.NewStore(database, cfgStore)
	jobs := galleryjobs.NewService(cfgStore, coord, gal, setStore, metrics, nil)
	return cfgStore, database, coord, gal, setStore, jobs
}

func seedRouterImage(t *testing.T, database *db.DB, cfg *config.Config, id, prompt, fn string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(cfg.ImagesDir, fn), routerTestPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	nowStr := utils.UTCNow(time.Now().UTC())
	err := database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			context.Background(),
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes, favorite, sort_seq)
			 VALUES (?, ?, '1024x1024', ?, ?, ?, 0, (SELECT COALESCE(MAX(sort_seq), 0) + 1 FROM gallery_entries))`,
			id, prompt, fn, nowStr, len(routerTestPNG),
		)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestP3CollectionsBatchAndTasksHandlers(t *testing.T) {
	cfgStore, database, coord, gal, setStore, jobs := newP3RouterHarness(t)
	cfg := cfgStore.Load()
	seedRouterImage(t, database, cfg, "r1", "one", "r1.png")
	seedRouterImage(t, database, cfg, "r2", "two", "r2.png")

	niSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"links":{"direct":"https://cdn.nodeimage.com/r1.png"}}`))
	}))
	defer niSrv.Close()
	niClient := nodeimage.NewClient(niSrv.URL, niSrv.Client())

	_ = database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		b, _ := json.Marshal(map[string]any{"enabled": true, "api_key": "ni-key"})
		_, err := conn.ExecContext(context.Background(), `INSERT OR REPLACE INTO settings_kv (key, value) VALUES ('nodeimage_settings', ?)`, string(b))
		return err
	})

	galH := NewGalleryHandler(cfgStore, gal, nil, nil, WithGallerySettings(setStore), WithGalleryNodeImageClient(niClient))
	colH := NewCollectionsHandler(cfgStore, gal, jobs)
	batchH := NewGalleryBatchHandler(cfgStore, gal, setStore, jobs, nil)
	taskH := NewGalleryTasksHandler(cfgStore, coord, gal, setStore, jobs)

	// 1. Create collection & add item & update favorite
	req := httptest.NewRequest(http.MethodPost, "/api/gallery/collections", strings.NewReader(`{"name":"Album A"}`))
	rec := httptest.NewRecorder()
	colH.CreateCollection(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateCollection status=%d body=%s", rec.Code, rec.Body.String())
	}
	var col galleryschema.GalleryCollection
	_ = json.Unmarshal(rec.Body.Bytes(), &col)

	addReq := httptest.NewRequest(http.MethodPost, "/api/gallery/collections/"+col.ID+"/items", strings.NewReader(`{"ids":["r1"]}`))
	addReq.SetPathValue("collection_id", col.ID)
	addRec := httptest.NewRecorder()
	colH.AddCollectionItems(addRec, addReq)
	if addRec.Code != http.StatusOK || !strings.Contains(addRec.Body.String(), `"changed_count":1`) {
		t.Fatalf("AddCollectionItems=%d %s", addRec.Code, addRec.Body.String())
	}

	favReq := httptest.NewRequest(http.MethodPatch, "/api/gallery/r1/favorite", strings.NewReader(`{"favorite":true}`))
	favReq.SetPathValue("image_id", "r1")
	favRec := httptest.NewRecorder()
	galH.UpdateFavorite(favRec, favReq)
	if favRec.Code != http.StatusOK || !strings.Contains(favRec.Body.String(), `"favorite":true`) {
		t.Fatalf("UpdateFavorite=%d %s", favRec.Code, favRec.Body.String())
	}

	// 2. Single NodeImage upload
	upReq := httptest.NewRequest(http.MethodPost, "/api/gallery/r1/nodeimage-upload", nil)
	upReq.SetPathValue("image_id", "r1")
	upRec := httptest.NewRecorder()
	galH.UploadNodeImage(upRec, upReq)
	if upRec.Code != http.StatusOK || !strings.Contains(upRec.Body.String(), `"https://cdn.nodeimage.com/r1.png"`) {
		t.Fatalf("UploadNodeImage=%d %s", upRec.Code, upRec.Body.String())
	}

	// 3. Batch download ZIP
	dlReq := httptest.NewRequest(http.MethodPost, "/api/gallery/batch/download", strings.NewReader(`{"ids":["r1","missing-r"]}`))
	dlRec := httptest.NewRecorder()
	batchH.DownloadBatch(dlRec, dlReq)
	if dlRec.Code != http.StatusOK || dlRec.Header().Get("X-Gallery-Exported-Count") != "1" || dlRec.Header().Get("X-Gallery-Missing-Count") != "1" {
		t.Fatalf("DownloadBatch code=%d headers=%v", dlRec.Code, dlRec.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(dlRec.Body.Bytes()), int64(dlRec.Body.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if len(names) == 0 {
		t.Fatalf("expected files in batch download zip")
	}

	// 4. Multipart import via POST /api/import
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, _ := mw.CreateFormFile("archive", "bundle.zip")
	_, _ = io.Copy(fw, bytes.NewReader(dlRec.Body.Bytes()))
	_ = mw.Close()

	impReq := httptest.NewRequest(http.MethodPost, "/api/import?async_job=true", &mpBuf)
	impReq.Header.Set("Content-Type", mw.FormDataContentType())
	impRec := httptest.NewRecorder()
	taskH.ImportArchive(impRec, impReq)
	if impRec.Code != http.StatusAccepted || !strings.Contains(impRec.Body.String(), `"queued"`) {
		t.Fatalf("ImportArchive=%d %s", impRec.Code, impRec.Body.String())
	}

	// 5. Missing thumbnail callback trigger on FilesHandler
	var missingThumb string
	filesH := NewFilesHandler(cfgStore, gal, WithOnMissingThumbnail(func(fn string) { missingThumb = fn }))
	thumbReq := httptest.NewRequest(http.MethodGet, "/api/thumb/r1.png", nil)
	thumbReq.SetPathValue("filename", "r1.png")
	thumbRec := httptest.NewRecorder()
	filesH.ServeThumbnail(thumbRec, thumbReq)
	if thumbRec.Code != http.StatusNotFound || missingThumb != "r1.png" {
		t.Fatalf("ServeThumbnail=%d missingThumb=%q", thumbRec.Code, missingThumb)
	}
}
