package routers

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/net/proxy"
	"golang.org/x/sync/singleflight"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
)

// HealthResponse matches GET /health JSON payload.
type HealthResponse struct {
	Status string `json:"status"`
	Time   string `json:"time"`
}

// VersionResponse matches backend/app/schemas/access.py VersionResponse.
type VersionResponse struct {
	Version    string  `json:"version"`
	GithubRepo string  `json:"github_repo"`
	ReleaseURL *string `json:"release_url"`
}

// LatestVersionResponse matches backend/app/schemas/access.py LatestVersionResponse.
type LatestVersionResponse struct {
	LatestVersion *string `json:"latest_version"`
	HasUpdate     bool    `json:"has_update"`
	CheckedAt     *string `json:"checked_at"`
}

type versionCacheEntry struct {
	fetchedAt time.Time
	latest    string
	checkedAt string
}

// StaticHandler implements /health, /api/version, /api/version/latest, /, /favicon.ico, and SPA/static serving.
type StaticHandler struct {
	cfgStore      *config.Store
	embeddedFS    fs.FS
	getenv        func(string) string
	nowFn         func() time.Time
	readyFn       func() bool
	releaseURLFmt string
	rawVersionFmt string
	httpClientFn  func(cfg *config.Config) *http.Client

	cacheMu      sync.Mutex
	latestCache  map[string]versionCacheEntry
	latestFlight singleflight.Group

	indexMu      sync.Mutex
	indexCache   map[string]indexCacheEntry
	buildDirMu   sync.Mutex
	buildDirMap  map[string]string
	embedIdxOnce sync.Once
	embedIdx     []byte
	embedIdxErr  error
}

// indexCacheEntry keeps a parsed frontend index.html alongside the file
// identity it was read from.
type indexCacheEntry struct {
	modTime time.Time
	size    int64
	raw     []byte
}

// StaticOption configures StaticHandler.
type StaticOption func(*StaticHandler)

// WithEmbeddedFS configures an embedded frontend fs.FS (used when -tags embed_frontend is active).
func WithEmbeddedFS(fsys fs.FS) StaticOption {
	return func(s *StaticHandler) {
		s.embeddedFS = fsys
	}
}

// WithReadyCheck configures a readiness predicate for /health.
func WithReadyCheck(fn func() bool) StaticOption {
	return func(s *StaticHandler) {
		s.readyFn = fn
	}
}

// WithStaticNowFunc injects a clock function for testing.
func WithStaticNowFunc(fn func() time.Time) StaticOption {
	return func(s *StaticHandler) {
		s.nowFn = fn
	}
}

// WithVersionFetchURLs overrides GitHub release and raw VERSION URL templates for testing.
func WithVersionFetchURLs(releaseFmt, rawFmt string) StaticOption {
	return func(s *StaticHandler) {
		if releaseFmt != "" {
			s.releaseURLFmt = releaseFmt
		}
		if rawFmt != "" {
			s.rawVersionFmt = rawFmt
		}
	}
}

// WithStaticHTTPClient injects an HTTP client factory for testing.
func WithStaticHTTPClient(fn func(*config.Config) *http.Client) StaticOption {
	return func(s *StaticHandler) {
		s.httpClientFn = fn
	}
}

// NewStaticHandler constructs a StaticHandler.
func NewStaticHandler(cfgStore *config.Store, opts ...StaticOption) *StaticHandler {
	s := &StaticHandler{
		cfgStore:      cfgStore,
		getenv:        os.Getenv,
		nowFn:         time.Now,
		releaseURLFmt: "https://api.github.com/repos/%s/releases/latest",
		rawVersionFmt: "https://raw.githubusercontent.com/%s/%s/VERSION",
		latestCache:   make(map[string]versionCacheEntry),
		indexCache:    make(map[string]indexCacheEntry),
		buildDirMap:   make(map[string]string),
	}
	s.httpClientFn = s.defaultHTTPClient
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *StaticHandler) defaultHTTPClient(cfg *config.Config) *http.Client {
	timeout := time.Duration(cfg.VersionCheckTimeoutSecs * float64(time.Second))
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: timeout,
		}).DialContext,
		MaxIdleConns:    10,
		IdleConnTimeout: 30 * time.Second,
	}
	proxyURL := strings.TrimSpace(cfg.DefaultUpstreamSocks5Proxy)
	if proxyURL != "" && !strings.Contains(proxyURL, "${") {
		if u, err := url.Parse(proxyURL); err == nil && strings.ToLower(u.Scheme) == "socks5" && u.Host != "" {
			var auth *proxy.Auth
			if u.User != nil {
				pwd, _ := u.User.Password()
				auth = &proxy.Auth{User: u.User.Username(), Password: pwd}
			}
			if dialer, err := proxy.SOCKS5("tcp", u.Host, auth, &net.Dialer{Timeout: timeout}); err == nil {
				if ctxDialer, ok := dialer.(proxy.ContextDialer); ok {
					tr.DialContext = ctxDialer.DialContext
				} else {
					tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
						return dialer.Dial(network, addr)
					}
				}
			}
		}
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

// Health handles GET /health.
func (s *StaticHandler) Health(w http.ResponseWriter, r *http.Request) {
	if s.readyFn != nil && !s.readyFn() {
		middleware.WriteError(
			w,
			middleware.CorrelationIDFromContext(r.Context()),
			http.StatusServiceUnavailable,
			"service_unavailable",
			"Service unavailable",
			nil,
			false,
		)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, HealthResponse{
		Status: "ok",
		Time:   utils.UTCNow(s.nowFn()),
	})
}

// Version handles GET /api/version.
func (s *StaticHandler) Version(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Load()
	var releaseURL *string
	if cfg.GitHubRepo != "" {
		u := "https://github.com/" + cfg.GitHubRepo + "/releases/latest"
		releaseURL = &u
	}
	middleware.WriteJSON(w, http.StatusOK, VersionResponse{
		Version:    cfg.ReadAppVersion(s.getenv),
		GithubRepo: cfg.GitHubRepo,
		ReleaseURL: releaseURL,
	})
}

func normalizeVersion(v string) string {
	return strings.TrimLeft(strings.TrimSpace(v), "vV")
}

func versionParts(v string) []int {
	norm := normalizeVersion(v)
	if norm == "" {
		return []int{0}
	}
	raw := strings.Split(norm, ".")
	parts := make([]int, len(raw))
	for i, piece := range raw {
		n, err := strconv.Atoi(piece)
		if err != nil {
			n = 0
		}
		parts[i] = n
	}
	return parts
}

func compareVersions(a, b string) int {
	leftSemver, rightSemver := "v"+normalizeVersion(a), "v"+normalizeVersion(b)
	if semver.IsValid(leftSemver) && semver.IsValid(rightSemver) {
		return semver.Compare(leftSemver, rightSemver)
	}
	left := versionParts(a)
	right := versionParts(b)
	width := max(len(left), len(right))
	for len(left) < width {
		left = append(left, 0)
	}
	for len(right) < width {
		right = append(right, 0)
	}
	for i := 0; i < width; i++ {
		if left[i] != right[i] {
			if left[i] > right[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

func (s *StaticHandler) fetchURLText(ctx context.Context, client *http.Client, targetURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gpt-image-linux-version-check")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	return body, resp.StatusCode, err
}

func (s *StaticHandler) fetchLatestReleaseVersion(ctx context.Context, cfg *config.Config, client *http.Client, repo string) string {
	urlStr := strings.ReplaceAll(s.releaseURLFmt, "%s", repo)
	body, status, err := s.fetchURLText(ctx, client, urlStr)
	if err != nil || status != http.StatusOK {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	tag, _ := payload["tag_name"].(string)
	return normalizeVersion(tag)
}

func (s *StaticHandler) fetchBranchVersionText(ctx context.Context, cfg *config.Config, client *http.Client, repo string) string {
	urlStr := s.rawVersionFmt
	urlStr = strings.Replace(urlStr, "%s", repo, 1)
	urlStr = strings.Replace(urlStr, "%s", cfg.VersionCheckBranch, 1)
	body, status, err := s.fetchURLText(ctx, client, urlStr)
	if err != nil || status != http.StatusOK {
		return ""
	}
	return normalizeVersion(string(body))
}

// LatestVersion handles GET /api/version/latest with process-level TTL caching.
// A singleflight collapses concurrent cache misses into one upstream fetch and
// keeps network I/O out of the cache mutex.
func (s *StaticHandler) LatestVersion(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Load()
	if !cfg.EnableVersionCheck || cfg.GitHubRepo == "" {
		middleware.WriteJSON(w, http.StatusOK, LatestVersionResponse{})
		return
	}

	repo := cfg.GitHubRepo
	currentVersion := cfg.ReadAppVersion(s.getenv)
	cacheTTL := time.Duration(cfg.VersionCheckCacheSeconds) * time.Second

	if entry, ok := s.cachedLatest(repo, cacheTTL); ok {
		s.writeLatestVersion(w, entry, currentVersion)
		return
	}

	// The fetch runs detached from any single request context so every caller
	// shares one bounded flight; http.Client.Timeout bounds each hop anyway.
	fetchCtx, cancel := context.WithTimeout(context.Background(), s.versionFetchBudget(cfg))
	defer cancel()
	v, _, _ := s.latestFlight.Do(repo, func() (any, error) {
		// Another flight may have refreshed the cache while we waited.
		if entry, ok := s.cachedLatest(repo, cacheTTL); ok {
			return entry, nil
		}
		client := s.httpClientFn(cfg)
		latest := s.fetchLatestReleaseVersion(fetchCtx, cfg, client, repo)
		if latest == "" {
			latest = s.fetchBranchVersionText(fetchCtx, cfg, client, repo)
		}
		entry := versionCacheEntry{latest: latest}
		if latest != "" {
			entry.checkedAt = utils.UTCNow(s.nowFn())
			entry.fetchedAt = s.nowFn()
			s.cacheMu.Lock()
			s.latestCache[repo] = entry
			s.cacheMu.Unlock()
		}
		return entry, nil
	})
	entry, _ := v.(versionCacheEntry)
	if entry.latest == "" {
		middleware.WriteJSON(w, http.StatusOK, LatestVersionResponse{})
		return
	}
	s.writeLatestVersion(w, entry, currentVersion)
}

func (s *StaticHandler) cachedLatest(repo string, ttl time.Duration) (versionCacheEntry, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	entry, ok := s.latestCache[repo]
	if !ok || s.nowFn().Sub(entry.fetchedAt) >= ttl {
		return versionCacheEntry{}, false
	}
	return entry, true
}

func (s *StaticHandler) writeLatestVersion(w http.ResponseWriter, entry versionCacheEntry, currentVersion string) {
	latest := entry.latest
	checkedAt := entry.checkedAt
	middleware.WriteJSON(w, http.StatusOK, LatestVersionResponse{
		LatestVersion: &latest,
		HasUpdate:     compareVersions(latest, currentVersion) > 0,
		CheckedAt:     &checkedAt,
	})
}

func (s *StaticHandler) versionFetchBudget(cfg *config.Config) time.Duration {
	timeout := time.Duration(cfg.VersionCheckTimeoutSecs * float64(time.Second))
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	// Release lookup plus the raw-VERSION fallback run sequentially.
	return 2*timeout + time.Second
}

func (s *StaticHandler) useEmbedded(cfg *config.Config) bool {
	if cfg == nil || cfg.FrontendBuildDirExplicit || !cfg.GoStaticEmbedded || s.embeddedFS == nil {
		return false
	}
	return true
}

func parseAcceptedEncodings(header string) (br, gzip bool) {
	// Single pass with sub-slicing: Accept-Encoding parsing runs for every
	// precompressed asset request, and strings.Split allocated a slice per comma
	// part plus one per parameter.
	for rest := header; rest != ""; {
		var part string
		if idx := strings.IndexByte(rest, ','); idx >= 0 {
			part, rest = rest[:idx], rest[idx+1:]
		} else {
			part, rest = rest, ""
		}
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		enc, params := part, ""
		hasParams := false
		if idx := strings.IndexByte(part, ';'); idx >= 0 {
			enc, params, hasParams = part[:idx], part[idx+1:], true
		}
		enc = strings.ToLower(strings.TrimSpace(enc))
		q := 1.0
		if hasParams {
			for {
				var param string
				if idx := strings.IndexByte(params, ';'); idx >= 0 {
					param, params = params[:idx], params[idx+1:]
				} else {
					param, params = params, ""
				}
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if ok && strings.ToLower(strings.TrimSpace(k)) == "q" {
					parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
					if err != nil {
						q = 0
					} else {
						q = parsed
					}
				}
				if params == "" {
					break
				}
			}
		}
		if q <= 0 {
			continue
		}
		switch enc {
		case "br":
			br = true
		case "gzip":
			gzip = true
		}
	}
	return br, gzip
}

func appendVaryHeader(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	if cur := h.Get("Vary"); cur != "" {
		h.Set("Vary", cur+", "+token)
	} else {
		h.Set("Vary", token)
	}
}

func assetContentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	switch ext {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json", ".map":
		return "application/json"
	case ".wasm":
		return "application/wasm"
	case ".webmanifest":
		return "application/manifest+json"
	default:
		return ""
	}
}

func writeNotFound(w http.ResponseWriter, r *http.Request, detail string) {
	middleware.WriteError(
		w,
		middleware.CorrelationIDFromContext(r.Context()),
		http.StatusNotFound,
		"not_found",
		detail,
		nil,
		false,
	)
}

func (s *StaticHandler) serveFrontendIndexBytes(w http.ResponseWriter, r *http.Request, raw []byte) bool {
	nonce, err := middleware.NewScriptNonce()
	if err != nil {
		middleware.WriteError(
			w,
			middleware.CorrelationIDFromContext(r.Context()),
			http.StatusInternalServerError,
			"internal_error",
			"Internal Server Error",
			nil,
			false,
		)
		return true
	}
	html := middleware.AddScriptNonceBytes(raw, nonce)
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", middleware.BuildContentSecurityPolicy(nonce))
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Length", strconv.Itoa(len(html)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(html)
	return true
}

// serveFrontendIndex serves index.html from disk, re-reading it only when the
// file identity (mtime/size) changes: SPA navigations are frequent and the page
// bytes are identical for every request.
func (s *StaticHandler) serveFrontendIndex(w http.ResponseWriter, r *http.Request, indexPath string) bool {
	info, err := os.Stat(indexPath)
	if err != nil {
		return false
	}
	s.indexMu.Lock()
	cached, ok := s.indexCache[indexPath]
	s.indexMu.Unlock()
	if ok && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return s.serveFrontendIndexBytes(w, r, cached.raw)
	}
	f, err := os.Open(indexPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil {
		return false
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	s.indexMu.Lock()
	if s.indexCache == nil {
		s.indexCache = make(map[string]indexCacheEntry)
	}
	s.indexCache[indexPath] = indexCacheEntry{modTime: finfo.ModTime(), size: int64(len(raw)), raw: raw}
	s.indexMu.Unlock()
	return s.serveFrontendIndexBytes(w, r, raw)
}

func (s *StaticHandler) serveEmbeddedIndex(w http.ResponseWriter, r *http.Request) bool {
	if s.embeddedFS == nil {
		return false
	}
	s.embedIdxOnce.Do(func() {
		s.embedIdx, s.embedIdxErr = fs.ReadFile(s.embeddedFS, "index.html")
	})
	if s.embedIdxErr != nil {
		return false
	}
	return s.serveFrontendIndexBytes(w, r, s.embedIdx)
}

// resolvedBuildDir resolves FrontendBuildDir once per configured value
// (Abs + EvalSymlinks + Stat per request is wasted work: the value only changes
// when the config snapshot does).
func (s *StaticHandler) resolvedBuildDir(rawDir string) (string, bool) {
	s.buildDirMu.Lock()
	cached, ok := s.buildDirMap[rawDir]
	s.buildDirMu.Unlock()
	if ok {
		return cached, true
	}
	abs, err := filepath.Abs(rawDir)
	if err != nil {
		return "", false
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		abs = resolved
	}
	info, serr := os.Stat(abs)
	if serr != nil || !info.IsDir() {
		return "", false
	}
	s.buildDirMu.Lock()
	if s.buildDirMap == nil {
		s.buildDirMap = make(map[string]string)
	}
	s.buildDirMap[rawDir] = abs
	s.buildDirMu.Unlock()
	return abs, true
}

func serveDiskFile(w http.ResponseWriter, r *http.Request, cfg *config.Config, filePath string) {
	origName := filepath.Base(filePath)
	if cfg != nil && cfg.GoStaticPrecompressed && r.Header.Get("Range") == "" && !strings.EqualFold(origName, "index.html") {
		if ct := assetContentType(origName); ct != "" {
			br, gz := parseAcceptedEncodings(r.Header.Get("Accept-Encoding"))
			candidates := make([]struct {
				path string
				enc  string
			}, 0, 2)
			if br {
				candidates = append(candidates, struct {
					path string
					enc  string
				}{filePath + ".br", "br"})
			}
			if gz {
				candidates = append(candidates, struct {
					path string
					enc  string
				}{filePath + ".gz", "gzip"})
			}
			for _, cand := range candidates {
				f, err := os.Open(cand.path)
				if err != nil {
					continue
				}
				info, serr := f.Stat()
				if serr == nil && !info.IsDir() {
					h := w.Header()
					h.Set("Content-Type", ct)
					h.Set("Content-Encoding", cand.enc)
					appendVaryHeader(h, "Accept-Encoding")
					http.ServeContent(w, r, origName, info.ModTime(), f)
					_ = f.Close()
					return
				}
				_ = f.Close()
			}
		}
	}

	f, err := os.Open(filePath)
	if err != nil {
		writeNotFound(w, r, "Not found")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		writeNotFound(w, r, "Not found")
		return
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func serveEmbeddedFile(w http.ResponseWriter, r *http.Request, cfg *config.Config, fsys fs.FS, relPath string) bool {
	origName := path.Base(relPath)
	if cfg != nil && cfg.GoStaticPrecompressed && r.Header.Get("Range") == "" && !strings.EqualFold(origName, "index.html") {
		if ct := assetContentType(origName); ct != "" {
			br, gz := parseAcceptedEncodings(r.Header.Get("Accept-Encoding"))
			candidates := make([]struct {
				path string
				enc  string
			}, 0, 2)
			if br {
				candidates = append(candidates, struct {
					path string
					enc  string
				}{relPath + ".br", "br"})
			}
			if gz {
				candidates = append(candidates, struct {
					path string
					enc  string
				}{relPath + ".gz", "gzip"})
			}
			for _, cand := range candidates {
				f, err := fsys.Open(cand.path)
				if err != nil {
					continue
				}
				info, serr := f.Stat()
				if serr == nil && !info.IsDir() {
					if rs, ok := f.(io.ReadSeeker); ok {
						h := w.Header()
						h.Set("Content-Type", ct)
						h.Set("Content-Encoding", cand.enc)
						appendVaryHeader(h, "Accept-Encoding")
						http.ServeContent(w, r, origName, info.ModTime(), rs)
						_ = f.Close()
						return true
					}
				}
				_ = f.Close()
			}
		}
	}

	f, err := fsys.Open(relPath)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return false
	}
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, info.Name(), info.ModTime(), rs)
		return true
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	if ct := assetContentType(origName); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
	return true
}

// Index handles GET /.
func (s *StaticHandler) Index(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Load()
	if s.useEmbedded(cfg) {
		if s.serveEmbeddedIndex(w, r) {
			return
		}
	} else {
		indexPath := filepath.Join(cfg.FrontendBuildDir, "index.html")
		if s.serveFrontendIndex(w, r, indexPath) {
			return
		}
	}
	middleware.WriteError(
		w,
		middleware.CorrelationIDFromContext(r.Context()),
		http.StatusInternalServerError,
		"internal_error",
		"Frontend build not found. Run `npm --prefix frontend run build`.",
		nil,
		false,
	)
}

// Favicon handles GET /favicon.ico.
func (s *StaticHandler) Favicon(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfgStore.Load()
	if s.useEmbedded(cfg) {
		if serveEmbeddedFile(w, r, cfg, s.embeddedFS, "favicon.ico") {
			return
		}
		writeNotFound(w, r, "Frontend favicon not found")
		return
	}
	favPath := filepath.Join(cfg.FrontendBuildDir, "favicon.ico")
	info, err := os.Stat(favPath)
	if err == nil && !info.IsDir() {
		serveDiskFile(w, r, cfg, favPath)
		return
	}
	writeNotFound(w, r, "Frontend favicon not found")
}

// AssetOrSPA handles GET /{full_path...}.
func (s *StaticHandler) AssetOrSPA(w http.ResponseWriter, r *http.Request) {
	s.ServePath(w, r, strings.TrimPrefix(r.PathValue("full_path"), "/"))
}

// ServePath serves a static asset under embeddedFS or FrontendBuildDir, or falls back to SPA index.html.
func (s *StaticHandler) ServePath(w http.ResponseWriter, r *http.Request, fullPath string) {
	fullPath = strings.TrimPrefix(fullPath, "/")
	if fullPath == "" {
		s.Index(w, r)
		return
	}
	if fullPath == "health" || fullPath == "api" || strings.HasPrefix(fullPath, "api/") {
		writeNotFound(w, r, "Not found")
		return
	}
	for _, seg := range strings.Split(fullPath, "/") {
		if seg == ".." {
			writeNotFound(w, r, "Not found")
			return
		}
	}

	cfg := s.cfgStore.Load()
	if s.useEmbedded(cfg) {
		rel := strings.TrimPrefix(path.Clean("/"+fullPath), "/")
		if rel != "" && rel != "." {
			if info, err := fs.Stat(s.embeddedFS, rel); err == nil && !info.IsDir() {
				if strings.HasPrefix(rel, "_app/immutable/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				if serveEmbeddedFile(w, r, cfg, s.embeddedFS, rel) {
					return
				}
			}
		}
		if s.serveEmbeddedIndex(w, r) {
			return
		}
		writeNotFound(w, r, "Not found")
		return
	}

	if buildDir, ok := s.resolvedBuildDir(cfg.FrontendBuildDir); ok {
		candidate := filepath.Join(buildDir, filepath.FromSlash(fullPath))
		resolved, rerr := filepath.EvalSymlinks(candidate)
		if rerr == nil {
			rel, relErr := filepath.Rel(buildDir, resolved)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				writeNotFound(w, r, "Not found")
				return
			}
			if finfo, ferr := os.Stat(resolved); ferr == nil && !finfo.IsDir() {
				if strings.HasPrefix(filepath.ToSlash(rel), "_app/immutable/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				serveDiskFile(w, r, cfg, resolved)
				return
			}
		} else {
			// Reject explicit path traversal even if target doesn't exist
			cleaned := filepath.Clean(candidate)
			rel, relErr := filepath.Rel(buildDir, cleaned)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				writeNotFound(w, r, "Not found")
				return
			}
		}

		indexPath := filepath.Join(buildDir, "index.html")
		if s.serveFrontendIndex(w, r, indexPath) {
			return
		}
	}

	writeNotFound(w, r, "Not found")
}
