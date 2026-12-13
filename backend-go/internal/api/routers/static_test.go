package routers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func TestHealthAndVersionAndLatestCache(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "VERSION"), []byte("v0.4.6\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.ProjectRoot = tmp
	cfg.GitHubRepo = "test/repo"
	cfg.EnableVersionCheck = true
	store := config.NewStore(cfg)

	var releaseCalls atomic.Int32
	var branchCalls atomic.Int32
	var releaseStatus atomic.Int32
	releaseStatus.Store(http.StatusOK)

	fakeGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "releases/latest") {
			releaseCalls.Add(1)
			if releaseStatus.Load() != http.StatusOK {
				w.WriteHeader(int(releaseStatus.Load()))
				return
			}
			_, _ = w.Write([]byte(`{"tag_name":"v0.4.8"}`))
			return
		}
		branchCalls.Add(1)
		_, _ = w.Write([]byte("0.4.9\n"))
	}))
	defer fakeGH.Close()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	h := NewStaticHandler(
		store,
		WithStaticNowFunc(func() time.Time { return now }),
		WithVersionFetchURLs(fakeGH.URL+"/repos/%s/releases/latest", fakeGH.URL+"/raw/%s/%s/VERSION"),
	)

	// /health
	rec := httptest.NewRecorder()
	h.Health(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/health code=%d", rec.Code)
	}
	var health HealthResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &health)
	if health.Status != "ok" || health.Time == "" {
		t.Fatalf("unexpected health: %+v", health)
	}

	// /api/version
	rec = httptest.NewRecorder()
	h.Version(rec, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	var ver VersionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &ver)
	if ver.Version != "v0.4.6" || ver.GithubRepo != "test/repo" {
		t.Fatalf("unexpected version: %+v", ver)
	}

	// /api/version/latest (caches hit)
	rec = httptest.NewRecorder()
	h.LatestVersion(rec, httptest.NewRequest(http.MethodGet, "/api/version/latest", nil))
	var latest1 LatestVersionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &latest1)
	if latest1.LatestVersion == nil || *latest1.LatestVersion != "0.4.8" || !latest1.HasUpdate {
		t.Fatalf("unexpected latest1: %+v", latest1)
	}

	rec = httptest.NewRecorder()
	h.LatestVersion(rec, httptest.NewRequest(http.MethodGet, "/api/version/latest", nil))
	if releaseCalls.Load() != 1 || branchCalls.Load() != 0 {
		t.Fatalf("expected cache hit, release=%d branch=%d", releaseCalls.Load(), branchCalls.Load())
	}

	// Expire cache and simulate release 404 -> fallback to raw VERSION
	now = now.Add(15 * time.Minute)
	releaseStatus.Store(http.StatusNotFound)
	rec = httptest.NewRecorder()
	h.LatestVersion(rec, httptest.NewRequest(http.MethodGet, "/api/version/latest", nil))
	var latest2 LatestVersionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &latest2)
	if latest2.LatestVersion == nil || *latest2.LatestVersion != "0.4.9" || branchCalls.Load() != 1 {
		t.Fatalf("expected fallback to branch VERSION, got %+v (branchCalls=%d)", latest2, branchCalls.Load())
	}
}

func TestStaticAssetsAndCSPNonceAndSPAFallback(t *testing.T) {
	t.Parallel()

	buildDir := t.TempDir()
	immDir := filepath.Join(buildDir, "_app", "immutable")
	if err := os.MkdirAll(immDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(buildDir, "index.html"), []byte(`<!doctype html><script>console.log(1)</script>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(immDir, "app.js"), []byte(`export const ok = true;`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(buildDir, "favicon.ico"), []byte("ICO"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.FrontendBuildDir = buildDir
	store := config.NewStore(cfg)
	h := NewStaticHandler(store)

	// Index with CSP nonce
	rec := httptest.NewRecorder()
	h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("index code=%d", rec.Code)
	}
	m := regexp.MustCompile(`<script nonce="([^"]+)">`).FindStringSubmatch(rec.Body.String())
	if len(m) != 2 {
		t.Fatalf("missing script nonce in %s", rec.Body.String())
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "'nonce-"+m[1]+"'") || !strings.Contains(csp, "worker-src 'self'") {
		t.Fatalf("unexpected CSP: %s", csp)
	}

	// Immutable asset 1-year cache
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{full_path...}", h.AssetOrSPA)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_app/immutable/app.js", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("immutable asset code=%d cache=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// SPA fallback
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gallery/album/1", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<script nonce=") {
		t.Fatalf("SPA fallback failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// API 404 is not swallowed by SPA fallback
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("api missing code=%d want 404", rec.Code)
	}

	// Traversal rejected
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/../../etc/passwd", nil))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMovedPermanently {
		t.Fatalf("traversal code=%d", rec.Code)
	}
}

func TestStaticPrecompressedNegotiationAndGzipBypass(t *testing.T) {
	t.Parallel()

	buildDir := t.TempDir()
	immDir := filepath.Join(buildDir, "_app", "immutable")
	if err := os.MkdirAll(immDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rawJS := bytes.Repeat([]byte(`export const ok = true;`), 80)
	brBytes := []byte("BROTLI_PAYLOAD_TEST")
	gzBytes := []byte("GZIP_PAYLOAD_TEST")

	if err := os.WriteFile(filepath.Join(buildDir, "index.html"), []byte(`<!doctype html><script>console.log(1)</script>`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Even if .br/.gz sidecars exist next to index.html, index.html must never be served precompressed.
	if err := os.WriteFile(filepath.Join(buildDir, "index.html.br"), []byte("BAD_STATIC_INDEX"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(immDir, "app.js"), rawJS, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(immDir, "app.js.br"), brBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(immDir, "app.js.gz"), gzBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.FrontendBuildDir = buildDir
	store := config.NewStore(cfg)
	h := NewStaticHandler(store)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.Index)
	mux.HandleFunc("GET /{full_path...}", h.AssetOrSPA)
	wrapped := middleware.TextOnlyGZip(32)(mux)

	// 1. Both br and gzip accepted -> .br wins, Content-Type matches .js, outer TextOnlyGZip passes through untouched.
	req := httptest.NewRequest(http.MethodGet, "/_app/immutable/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("br code=%d", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("Content-Encoding=%q want br", rec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("Content-Type=%q want javascript", rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary=%q missing Accept-Encoding", rec.Header().Get("Vary"))
	}
	if !bytes.Equal(rec.Body.Bytes(), brBytes) {
		t.Fatalf("expected raw precompressed .br payload without double-compression")
	}

	// 2. br;q=0, gzip -> .gz selected.
	req = httptest.NewRequest(http.MethodGet, "/_app/immutable/app.js", nil)
	req.Header.Set("Accept-Encoding", "br;q=0, gzip")
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" || !bytes.Equal(rec.Body.Bytes(), gzBytes) {
		t.Fatalf("expected precompressed .gz payload, enc=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.Bytes())
	}

	// 3. Range request falls back to uncompressed file.
	req = httptest.NewRequest(http.MethodGet, "/_app/immutable/app.js", nil)
	req.Header.Set("Accept-Encoding", "br, gzip")
	req.Header.Set("Range", "bytes=0-5")
	rec = httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "export" {
		t.Fatalf("Range request fallback failed: code=%d enc=%q body=%q", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	// 4. index.html still injects per-request CSP nonce even if index.html.br exists.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "br")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" || !strings.Contains(rec.Body.String(), "<script nonce=") {
		t.Fatalf("index.html must inject nonce and ignore .br sidecar: enc=%q body=%q", rec.Header().Get("Content-Encoding"), rec.Body.String())
	}

	// 5. Rollback switch GO_STATIC_PRECOMPRESSED=false serves uncompressed disk bytes directly.
	offCfg := cfg.Clone()
	offCfg.GoStaticPrecompressed = false
	store.Swap(offCfg)
	req = httptest.NewRequest(http.MethodGet, "/_app/immutable/app.js", nil)
	req.Header.Set("Accept-Encoding", "br")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), rawJS) {
		t.Fatalf("expected uncompressed JS when GO_STATIC_PRECOMPRESSED=false, enc=%q", rec.Header().Get("Content-Encoding"))
	}
}

func TestStaticEmbeddedFSAndOverrides(t *testing.T) {
	t.Parallel()

	diskDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(diskDir, "index.html"), []byte(`<!doctype html><script>console.log("disk")</script>`), 0o600); err != nil {
		t.Fatal(err)
	}

	memFS := fstest.MapFS{
		"index.html": {
			Data: []byte(`<!doctype html><script>console.log("embedded")</script>`),
		},
		"favicon.ico": {
			Data: []byte("EMBEDDED_ICO"),
		},
		"_app/immutable/app.js": {
			Data: []byte(`export const embedded = true;`),
		},
		"_app/immutable/app.js.br": {
			Data: []byte("EMBEDDED_BR"),
		},
	}

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.FrontendBuildDir = diskDir
	cfg.FrontendBuildDirExplicit = false
	cfg.GoStaticEmbedded = true
	store := config.NewStore(cfg)

	h := NewStaticHandler(store, WithEmbeddedFS(memFS))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.Index)
	mux.HandleFunc("GET /favicon.ico", h.Favicon)
	mux.HandleFunc("GET /{full_path...}", h.AssetOrSPA)

	// Embedded index with nonce
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"embedded"`) || !strings.Contains(rec.Body.String(), "<script nonce=") {
		t.Fatalf("embedded index failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Embedded precompressed immutable asset
	req := httptest.NewRequest(http.MethodGet, "/_app/immutable/app.js", nil)
	req.Header.Set("Accept-Encoding", "br")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK ||
		rec.Header().Get("Content-Encoding") != "br" ||
		rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" ||
		rec.Body.String() != "EMBEDDED_BR" {
		t.Fatalf("embedded asset failed: code=%d enc=%q cc=%q body=%q",
			rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("Cache-Control"), rec.Body.String())
	}

	// Embedded favicon
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "EMBEDDED_ICO" {
		t.Fatalf("embedded favicon failed: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// SPA fallback & API 404 & traversal rejection
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/gallery/collection/42", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"embedded"`) {
		t.Fatalf("embedded SPA fallback failed: code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("embedded api 404 failed: code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServePath(rec, httptest.NewRequest(http.MethodGet, "/x", nil), "../secret")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("embedded traversal failed: code=%d", rec.Code)
	}

	// Explicit FRONTEND_BUILD_DIR overrides embedded FS.
	explicitCfg := cfg.Clone()
	explicitCfg.FrontendBuildDirExplicit = true
	store.Swap(explicitCfg)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rec.Body.String(), `"disk"`) {
		t.Fatalf("expected explicit FRONTEND_BUILD_DIR to override embedded FS, got %s", rec.Body.String())
	}

	// Rollback switch GO_STATIC_EMBEDDED=false falls back to disk even without FRONTEND_BUILD_DIR explicit.
	rollbackCfg := cfg.Clone()
	rollbackCfg.FrontendBuildDirExplicit = false
	rollbackCfg.GoStaticEmbedded = false
	store.Swap(rollbackCfg)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rec.Body.String(), `"disk"`) {
		t.Fatalf("expected GO_STATIC_EMBEDDED=false to fall back to disk, got %s", rec.Body.String())
	}
}

func TestCompareVersionsSemVer(t *testing.T) {
	for _, pair := range [][2]string{
		{"v3.0.0", "v3.0.0-beta.2"},
		{"v3.0.0-rc.1", "v3.0.0-beta.9"},
		{"v3.0.0-beta.10", "v3.0.0-beta.2"},
		{"3.1", "3.0"},
	} {
		if got := compareVersions(pair[0], pair[1]); got <= 0 {
			t.Errorf("compareVersions(%q, %q) = %d, want positive", pair[0], pair[1], got)
		}
	}
	if got := compareVersions("v3.0.0+build.2", "v3.0.0+build.1"); got != 0 {
		t.Errorf("compareVersions with build metadata = %d, want zero", got)
	}
}

func TestStaticIndexCacheFollowsFileIdentity(t *testing.T) {
	t.Parallel()

	buildDir := t.TempDir()
	indexPath := filepath.Join(buildDir, "index.html")
	if err := os.WriteFile(indexPath, []byte(`<!doctype html><script>old()</script>`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.FrontendBuildDir = buildDir
	store := config.NewStore(cfg)
	h := NewStaticHandler(store)

	body := func() string {
		rec := httptest.NewRecorder()
		h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("index code=%d body=%s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	if first := body(); !strings.Contains(first, "old()") {
		t.Fatalf("unexpected first body: %s", first)
	}

	// Rewriting the file must invalidate the cached bytes (mtime/size identity).
	if err := os.WriteFile(indexPath, []byte(`<!doctype html><script>new()</script>`), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(indexPath, future, future); err != nil {
		t.Fatal(err)
	}
	if second := body(); !strings.Contains(second, "new()") {
		t.Fatalf("stale index served after rewrite: %s", second)
	}

	// Cached bytes must not freeze the per-request CSP nonce.
	nonceRe := regexp.MustCompile(`<script nonce="([^"]+)"`)
	n1 := nonceRe.FindStringSubmatch(body())
	n2 := nonceRe.FindStringSubmatch(body())
	if len(n1) != 2 || len(n2) != 2 || n1[1] == n2[1] {
		t.Fatalf("nonce must be unique per request: %v / %v", n1, n2)
	}
}

func TestStaticBuildDirResolutionFollowsConfigSwap(t *testing.T) {
	t.Parallel()

	dirA := t.TempDir()
	dirB := t.TempDir()
	for dir, marker := range map[string]string{dirA: "page-a", dirB: "page-b"} {
		if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<script>window.page="`+marker+`"</script>`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.FrontendBuildDir = dirA
	store := config.NewStore(cfg)
	h := NewStaticHandler(store)

	body := func() string {
		rec := httptest.NewRecorder()
		h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("index code=%d", rec.Code)
		}
		return rec.Body.String()
	}
	if got := body(); !strings.Contains(got, "page-a") {
		t.Fatalf("expected dir A page, got %s", got)
	}

	next, _ := config.Load(func(string) (string, bool) { return "", false })
	next.FrontendBuildDir = dirB
	store.Swap(next)
	if got := body(); !strings.Contains(got, "page-b") {
		t.Fatalf("expected dir B page after config swap, got %s", got)
	}
}

func TestHasDotDotSegment(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{
		"":                        false,
		"..":                      true,
		"../":                     true,
		"a/../b":                  true,
		"foo/..":                  true,
		"/..":                     true,
		"..foo":                   false,
		"foo..bar":                false,
		"a/...b":                  false,
		"a/...":                   false,
		"assets/_app/immutable/x": false,
		"..a/..b/..c":             false,
		"a/../../etc/passwd":      true,
	}
	for p, want := range cases {
		if got := hasDotDotSegment(p); got != want {
			t.Errorf("hasDotDotSegment(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestResolveDiskAssetCachesAndRevalidates(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	asset := filepath.Join(tmp, "assets", "app.js")
	if err := os.MkdirAll(filepath.Dir(asset), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(asset, []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStaticHandler(config.NewStore(nil))

	ent, status := s.resolveDiskAsset(tmp, "assets/app.js")
	if status != diskAssetFile {
		t.Fatalf("expected file status, got %v", status)
	}
	if ent.resolved != asset {
		t.Fatalf("resolved = %q, want %q", ent.resolved, asset)
	}
	if ent.immutable {
		t.Fatal("plain asset must not be marked immutable")
	}

	// Second resolution must come from the cache.
	if _, ok := s.assetCache[tmp+"\x00assets/app.js"]; !ok {
		t.Fatal("expected resolved path to be cached")
	}
	if _, status := s.resolveDiskAsset(tmp, "assets/app.js"); status != diskAssetFile {
		t.Fatalf("cached resolution status = %v, want file", status)
	}

	// Deleting the file must fall back to missing despite the cached path.
	if err := os.Remove(asset); err != nil {
		t.Fatal(err)
	}
	if _, status := s.resolveDiskAsset(tmp, "assets/app.js"); status != diskAssetMissing {
		t.Fatalf("deleted asset status = %v, want missing", status)
	}

	// Traversal attempts are rejected and never cached.
	if _, status := s.resolveDiskAsset(tmp, "assets/../../etc/passwd"); status != diskAssetEscaped {
		t.Fatalf("escaped traversal status = %v, want escaped", status)
	}
	if _, status := s.resolveDiskAsset(tmp, "missing.js"); status != diskAssetMissing {
		t.Fatalf("missing asset status = %v, want missing", status)
	}
	for k := range s.assetCache {
		if strings.Contains(k, "missing") || strings.Contains(k, "..") {
			t.Fatalf("unexpected cached key %q", k)
		}
	}
}
