package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/app"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func testGatewayConfig(t *testing.T) *config.Config {
	t.Helper()
	buildDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(buildDir, "index.html"), []byte(`<!doctype html><script>app()</script>`), 0o600)
	_ = os.WriteFile(filepath.Join(buildDir, "favicon.ico"), []byte("ICO"), 0o600)

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.AllowUnauthenticated = true
	cfg.FrontendBuildDir = buildDir
	cfg.AccessKeyCookieName = "gpt_image_access"
	cfg.AccessCookieSecure = false
	return cfg
}

func TestGatewayMiddlewareGzipSPAAndOverallConfigReload(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")

	cfg := testGatewayConfig(t)
	cfg.DataDir = tmp
	cfg.DatabaseFile = dbPath
	cfg.ImagesDir = filepath.Join(tmp, "images")
	cfg.ThumbnailsDir = filepath.Join(tmp, "images", "thumbs")
	cfg.MasksDir = filepath.Join(tmp, "images", "masks")
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(100)
	d, err := db.Open(cfgStore, metrics, slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := d.HandshakeSchema(context.Background()); err != nil {
		t.Fatalf("HandshakeSchema: %v", err)
	}
	if err := d.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), `INSERT OR REPLACE INTO overall_config_values (name, env_value, override_value, is_env_set, updated_at) VALUES ('ALLOW_UNAUTHENTICATED', 'true', NULL, 1, '2026-01-01T00:00:00+00:00')`)
		return err
	}); err != nil {
		t.Fatalf("seed ALLOW_UNAUTHENTICATED row: %v", err)
	}

	container, err := app.New(context.Background(), cfgStore, slog.Default(), app.WithDB(d), app.WithMetrics(metrics))
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	defer container.Shutdown(context.Background())

	gw := New(container)
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	// 1. Gzip + correlation ID on JSON API response and SPA fallback.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/settings", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/settings: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Correlation-ID") == "" {
		t.Fatalf("GET /api/settings unexpected: status=%d corr=%q", resp.StatusCode, resp.Header.Get("X-Correlation-ID"))
	}
	if resp.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(bodyBytes))
		if err != nil {
			t.Fatalf("gzip decode: %v", err)
		}
		_, _ = io.ReadAll(zr)
		_ = zr.Close()
	}

	// SPA fallback on unknown UI route, 404 on unknown /api/* route.
	rec := httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/workspace/demo", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<!doctype html>`) {
		t.Fatalf("SPA fallback failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown /api/*, got %d", rec.Code)
	}

	// 2. Native P2/P3/P4/P5 routes and 405 Method Not Allowed on bad HTTP method.
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gallery", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/gallery expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	colCreateReq := httptest.NewRequest(http.MethodPost, "/api/gallery/collections", strings.NewReader(`{"name":"Standalone Album"}`))
	colCreateReq.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, colCreateReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/gallery/collections expected 201, got %d (%s)", rec.Code, rec.Body.String())
	}
	putJobs := httptest.NewRequest(http.MethodPut, "/api/generate/jobs", nil)
	putJobs.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, putJobs)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("PUT /api/generate/jobs expected 405 Allow=GET, HEAD; got %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	postGallery := httptest.NewRequest(http.MethodPost, "/api/gallery", strings.NewReader(`{}`))
	postGallery.Header.Set("Origin", "http://example.com")
	postGallery.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, postGallery)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "DELETE" || !strings.Contains(rec.Body.String(), `"Method Not Allowed"`) {
		t.Fatalf("POST /api/gallery expected 405 Allow=DELETE Method Not Allowed; got %d Allow=%q body=%s", rec.Code, rec.Header().Get("Allow"), rec.Body.String())
	}
	putVersion := httptest.NewRequest(http.MethodPut, "/api/version", strings.NewReader(`{}`))
	putVersion.Header.Set("Origin", "http://example.com")
	putVersion.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, putVersion)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
		t.Fatalf("PUT /api/version expected 405 Allow=GET; got %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent/conversations", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/agent/conversations expected 200, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/prompt/optimizer-system-prompt", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/prompt/optimizer-system-prompt expected 200, got %d", rec.Code)
	}

	// 3. Native PUT /api/settings/overall-config triggers immediate reload of ENABLE_METRICS via Reloader.
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected /api/metrics=404 initially, got %d", rec.Code)
	}
	putReq := httptest.NewRequest(http.MethodPut, "/api/settings/overall-config", strings.NewReader(`{"updates":[{"name":"ENABLE_METRICS","value":"true"}]}`))
	putReq.Header.Set("Origin", "http://example.com")
	putReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, putReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings/overall-config failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /api/metrics=200 immediately after PUT overall-config, got %d (%s)", rec.Code, rec.Body.String())
	}
	var metricsPayload struct {
		Counters map[string]int64 `json:"counters"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &metricsPayload); err != nil {
		t.Fatalf("unmarshal /api/metrics: %v", err)
	}
}
