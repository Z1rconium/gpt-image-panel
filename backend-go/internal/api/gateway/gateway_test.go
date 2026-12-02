package gateway

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestGatewayProxyHeadersSSEAndSpoofProtection(t *testing.T) {
	t.Parallel()

	var seenSecret, seenClientIP, seenTrustedProxy, seenHost, seenAcceptEnc, seenCorrID string
	upstreamCanceled := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sse" {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "private, no-store")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, ": keep-alive\n\n")
			flusher.Flush()
			<-r.Context().Done()
			close(upstreamCanceled)
			return
		}
		seenSecret = r.Header.Get("X-Gateway-Secret")
		seenClientIP = r.Header.Get("X-Gateway-Client-IP")
		seenTrustedProxy = r.Header.Get("X-Gateway-Trusted-Proxy")
		seenHost = r.Host
		seenAcceptEnc = r.Header.Get("Accept-Encoding")
		seenCorrID = r.Header.Get("X-Correlation-ID")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.Repeat(`{"k":"value"}`, 200))
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	cfg := testGatewayConfig(t)
	cfg.TrustProxyHeaders = true
	cfg.TrustedProxyIPs = "127.0.0.1"
	gw := New(config.NewStore(cfg), u, nil, WithSharedSecret("gw-secret-123"))

	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()

	// 1. Proxied API call strips spoofed gateway headers, forwards real IP & correlation ID, and gzips once
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/settings", nil)
	req.Host = "panel.example.com"
	req.Header.Set("X-Forwarded-For", "203.0.113.42, 127.0.0.1")
	req.Header.Set("X-Gateway-Secret", "spoofed")
	req.Header.Set("X-Gateway-Client-IP", "1.2.3.4")
	req.Header.Set("Accept-Encoding", "gzip")

	client := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/settings: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if seenSecret != "gw-secret-123" || seenClientIP != "203.0.113.42" || seenTrustedProxy != "1" {
		t.Fatalf("unexpected gateway headers: secret=%q ip=%q trusted=%q", seenSecret, seenClientIP, seenTrustedProxy)
	}
	if seenHost != "panel.example.com" {
		t.Fatalf("upstream Host=%q want panel.example.com", seenHost)
	}
	if seenAcceptEnc != "" {
		t.Fatalf("upstream Accept-Encoding=%q want empty", seenAcceptEnc)
	}
	if seenCorrID == "" || resp.Header.Get("X-Correlation-ID") != seenCorrID {
		t.Fatalf("correlation ID mismatch: upstream=%q resp=%q", seenCorrID, resp.Header.Get("X-Correlation-ID"))
	}
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzipped response, got %q", resp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("gzip decode: %v", err)
	}
	_, _ = io.ReadAll(zr)
	_ = zr.Close()

	// 2. SSE streaming arrives immediately and propagates client disconnect
	ctx, cancel := context.WithCancel(context.Background())
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/sse", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/sse: %v", err)
	}
	if sseResp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("SSE must not be gzipped: %q", sseResp.Header.Get("Content-Encoding"))
	}
	lineCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(sseResp.Body).ReadString('\n')
		lineCh <- line
	}()
	select {
	case line := <-lineCh:
		if line != ": keep-alive\n" {
			t.Fatalf("unexpected SSE line=%q", line)
		}
	case <-time.After(time.Second):
		t.Fatal("SSE keep-alive did not flush immediately")
	}
	cancel()
	sseResp.Body.Close()

	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream SSE context did not cancel after client disconnect")
	}
}

func TestGatewayRouteDisableToggleAndDeadUpstream(t *testing.T) {
	t.Parallel()

	proxiedVersion := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			proxiedVersion = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"version":"from-python","github_repo":"","release_url":null}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	cfg := testGatewayConfig(t)
	cfg.GoRoutesDisable = map[string]bool{"version": true}
	gw := New(config.NewStore(cfg), u, nil)

	rec := httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	if !proxiedVersion || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-python") {
		t.Fatalf("GO_ROUTES_DISABLE=version did not fall back to proxy: proxied=%v code=%d body=%s", proxiedVersion, rec.Code, rec.Body.String())
	}

	// Dead upstream returns 502 error envelope
	deadURL, _ := url.Parse("http://127.0.0.1:1")
	gwDead := New(config.NewStore(testGatewayConfig(t)), deadURL, nil)
	rec = httptest.NewRecorder()
	gwDead.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), `"upstream_error"`) {
		t.Fatalf("dead upstream code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGatewayP2PartialMethodProxyingAndOverallConfigReload(t *testing.T) {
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

	var proxied []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = append(proxied, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPut && r.URL.Path == "/api/settings/overall-config" {
			_ = d.WriteTx(context.Background(), func(conn *sql.Conn) error {
				_, err := conn.ExecContext(
					context.Background(),
					`INSERT INTO overall_config_values (name, env_value, override_value, is_env_set, updated_at, override_updated_at)
					 VALUES ('ENABLE_METRICS', 'false', 'true', 0, '2026-01-01', '2026-01-01')`,
				)
				return err
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	gw := New(cfgStore, u, slog.Default(), WithDB(d), WithMetrics(metrics))

	// GET /api/gallery -> native Go (not proxied)
	rec := httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gallery", nil))
	if rec.Code != http.StatusOK || len(proxied) != 0 {
		t.Fatalf("GET /api/gallery should be native: code=%d proxied=%v body=%s", rec.Code, proxied, rec.Body.String())
	}

	// P3 gallery write routes are handled natively; PUT/other non-native routes proxy cleanly.
	colCreateReq := httptest.NewRequest(http.MethodPost, "/api/gallery/collections", strings.NewReader(`{"name":"Proxy Fallback Album"}`))
	colCreateReq.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, colCreateReq)
	if rec.Code != http.StatusCreated || len(proxied) != 0 {
		t.Fatalf("POST /api/gallery/collections should be native 201: code=%d proxied=%v body=%s", rec.Code, proxied, rec.Body.String())
	}

	// Non-native methods proxy cleanly (never 405!), while P5 GET/PUT overall-config is now native.
	reqColPut := httptest.NewRequest(http.MethodPut, "/api/gallery/collections", nil)
	reqColPut.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, reqColPut)
	if rec.Code != http.StatusOK || len(proxied) != 1 {
		t.Fatalf("PUT /api/gallery/collections expected 200 proxy, got %d proxied=%v (%s)", rec.Code, proxied, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings/overall-config", nil))
	if rec.Code != http.StatusOK || len(proxied) != 1 {
		t.Fatalf("GET /api/settings/overall-config expected native 200, got %d proxied=%v (%s)", rec.Code, proxied, rec.Body.String())
	}

	// Native PUT /api/settings/overall-config triggers immediate reload of ENABLE_METRICS without proxying.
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
	if rec.Code != http.StatusOK || len(proxied) != 1 {
		t.Fatalf("PUT /api/settings/overall-config: code=%d proxied=%v body=%s", rec.Code, proxied, rec.Body.String())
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
	if metricsPayload.Counters["gateway.proxied_requests"] != 1 {
		t.Fatalf("expected gateway.proxied_requests=1 (only PUT /api/gallery/collections), got %d", metricsPayload.Counters["gateway.proxied_requests"])
	}

	// GO_ROUTES_DISABLE falls back P2/P3/P5 routes to proxy and increments gateway.proxied_requests
	disabledCfg := cfgStore.Load().Clone()
	disabledCfg.GoRoutesDisable = map[string]bool{
		"gallery.list":                   true,
		"gallery.collections.create":     true,
		"gallery.delete_all":             true,
		"settings.overall_config.update": true,
	}
	cfgStore.Swap(disabledCfg)
	proxiedBefore := len(proxied)
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gallery", nil))
	if rec.Code != http.StatusOK || len(proxied) != proxiedBefore+1 {
		t.Fatalf("expected GO_ROUTES_DISABLE=gallery.list to proxy, code=%d proxied=%v", rec.Code, proxied)
	}
	delReq := httptest.NewRequest(http.MethodDelete, "/api/gallery", nil)
	delReq.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, delReq)
	if rec.Code != http.StatusOK || len(proxied) != proxiedBefore+2 {
		t.Fatalf("expected GO_ROUTES_DISABLE=gallery.delete_all to proxy, code=%d proxied=%v", rec.Code, proxied)
	}
	putFallback := httptest.NewRequest(http.MethodPut, "/api/settings/overall-config", strings.NewReader(`{"updates":[]}`))
	putFallback.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	gw.Handler().ServeHTTP(rec, putFallback)
	if rec.Code != http.StatusOK || len(proxied) != proxiedBefore+3 {
		t.Fatalf("expected GO_ROUTES_DISABLE=settings.overall_config.update to proxy, code=%d proxied=%v", rec.Code, proxied)
	}

	// Standalone Gateway (upstreamURL == nil) serves P4/P5 routes without ServeMux collisions & returns 405 on bad methods.
	standaloneGW := New(cfgStore, nil, slog.Default(), WithDB(d), WithMetrics(metrics))
	rec = httptest.NewRecorder()
	standaloneGW.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/generate/jobs", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("standalone GET /api/generate/jobs: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	standaloneGW.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("standalone GET /api/settings: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	standaloneGW.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent/conversations", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("standalone GET /api/agent/conversations: code=%d body=%s", rec.Code, rec.Body.String())
	}
	putJobs := httptest.NewRequest(http.MethodPut, "/api/generate/jobs", nil)
	putJobs.Header.Set("Origin", "http://example.com")
	rec = httptest.NewRecorder()
	standaloneGW.Handler().ServeHTTP(rec, putJobs)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("standalone PUT /api/generate/jobs expected 405, got %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = httptest.NewRecorder()
	standaloneGW.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/prompt/optimizer-system-prompt", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("standalone GET /api/prompt/optimizer-system-prompt: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
