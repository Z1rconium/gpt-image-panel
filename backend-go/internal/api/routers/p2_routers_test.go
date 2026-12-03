package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	accesssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/access"
	runtimemetrics "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/runtime_metrics"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	snippetsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/snippets"
)

func setupRouterTestEnv(t *testing.T) (*config.Store, *db.DB, *observability.MetricsStore, string) {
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
		case "ACCESS_KEY":
			return "test-access-key", true
		case "ACCESS_COOKIE_SECURE":
			return "false", true
		case "ENABLE_METRICS":
			return "true", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(100)
	d, err := db.Open(cfgStore, metrics, slog.Default())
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
	return cfgStore, d, metrics, imagesDir
}

func TestFilesGallerySnippetsMetricsAndAccessHandlers(t *testing.T) {
	t.Parallel()

	cfgStore, d, metrics, imagesDir := setupRouterTestEnv(t)
	ctx := context.Background()

	// Seed gallery image + files
	imgBytes := []byte("0123456789ABCDEF")
	if err := os.WriteFile(filepath.Join(imagesDir, "pic.png"), imgBytes, 0o644); err != nil {
		t.Fatalf("write image: %v", err)
	}
	thumbName, _ := media.ThumbnailFilenameForImage("pic.png")
	if err := os.WriteFile(filepath.Join(imagesDir, "thumbs", thumbName), []byte("WEBP"), 0o644); err != nil {
		t.Fatalf("write thumb: %v", err)
	}
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, model, output_format, api_preset_name, favorite, bytes, sort_seq)
			 VALUES ('img-1', 'hello world', '1024x1024', 'pic.png', '2026-01-01T00:00:00+00:00', 'gpt-image-2', 'png', 'Default', 0, 16, 1)`,
		)
		return err
	}); err != nil {
		t.Fatalf("seed gallery: %v", err)
	}

	coordStore := coordination.NewStore(d)
	galStore := gallerystore.NewStore(d)
	snipStore := snippetsstore.NewStore(d)
	rmSvc := runtimemetrics.New(cfgStore, db.NewOverallConfigReloader(d, cfgStore.Load(), cfgStore), d, coordStore, metrics, slog.Default())
	_ = rmSvc.RefreshOnce(ctx)

	accessH := NewAccessHandler(cfgStore, accesssvc.NewService(cfgStore, coordStore, nil))
	filesH := NewFilesHandler(cfgStore, galStore)
	galH := NewGalleryHandler(cfgStore, galStore, metrics, slog.Default())
	snipH := NewSnippetsHandler(cfgStore, snipStore)
	metH := NewMetricsHandler(cfgStore, rmSvc)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/access/status", accessH.Status)
	mux.HandleFunc("POST /api/access", accessH.Unlock)
	mux.HandleFunc("GET /api/image/{filename}", filesH.ServeImage)
	mux.HandleFunc("GET /api/thumb/{filename}", filesH.ServeThumbnail)
	mux.HandleFunc("GET /api/download/{filename}", filesH.DownloadImage)
	mux.HandleFunc("GET /api/gallery", galH.List)
	mux.HandleFunc("POST /api/gallery/search", galH.Search)
	mux.HandleFunc("POST /api/gallery/thumbnails/status", galH.ThumbnailStatuses)
	mux.HandleFunc("GET /api/gallery/{image_id}", galH.Detail)
	mux.HandleFunc("GET /api/prompt-snippets", snipH.List)
	mux.HandleFunc("POST /api/prompt-snippets", snipH.Create)
	mux.HandleFunc("POST /api/prompt-snippets/search", snipH.Search)
	mux.HandleFunc("PATCH /api/prompt-snippets/{snippet_id}", snipH.Update)
	mux.HandleFunc("DELETE /api/prompt-snippets/{snippet_id}", snipH.Delete)
	mux.HandleFunc("GET /api/metrics", metH.GetMetrics)
	mux.HandleFunc("GET /api/metrics/prometheus", metH.GetPrometheus)

	// 1. Access unlock
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/access", strings.NewReader(`{"access_key":"test-access-key"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("POST /api/access: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Range request on /api/image/pic.png
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/image/pic.png", nil)
	req.Header.Set("Range", "bytes=0-3")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "0123" {
		t.Fatalf("Range GET /api/image/pic.png: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 3. X-Accel-Redirect toggle
	cfg := cfgStore.Load().Clone()
	cfg.EnableNginxAccelRedirect = true
	cfgStore.Swap(cfg)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/thumb/pic.png", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Accel-Redirect") != "/_protected/thumbs/"+thumbName {
		t.Fatalf("X-Accel-Redirect thumb: code=%d hdr=%q", rec.Code, rec.Header().Get("X-Accel-Redirect"))
	}
	cfg.EnableNginxAccelRedirect = false
	cfgStore.Swap(cfg)

	// 4. GET /api/gallery with prompt -> 422
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gallery?prompt=hello", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("GET /api/gallery?prompt=hello: expected 422, got %d", rec.Code)
	}

	// 5. Snippets CRUD
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/prompt-snippets", bytes.NewBufferString(`{"title":"Hero","prompt":"cinematic"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/prompt-snippets: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/prompt-snippets/"+created.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/prompt-snippets: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Metrics JSON & Prometheus
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/metrics", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true`) {
		t.Fatalf("GET /api/metrics: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/metrics/prometheus", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gpt_image_panel_") {
		t.Fatalf("GET /api/metrics/prometheus: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
