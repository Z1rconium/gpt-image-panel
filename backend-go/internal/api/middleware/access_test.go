package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/security"
)

func baseTestConfig() *config.Config {
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.AllowUnauthenticated = true
	cfg.AccessKeyCookieName = "gpt_image_access"
	cfg.AccessCookieSecure = false
	return cfg
}

func TestAccessControlMiddlewareOrderAndHeaders(t *testing.T) {
	t.Parallel()

	cfg := baseTestConfig()
	cfg.AllowUnauthenticated = false
	cfg.AccessKey = "secret-key"
	cfg.AllowedHosts = "panel.example.com"
	cfg.IPAllowlist = "10.0.0.0/8"

	store := config.NewStore(cfg)
	h := AccessControl(store, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{
			"client_ip": ClientIPFromContext(r.Context()),
			"corr_id":   CorrelationIDFromContext(r.Context()),
		})
	}))

	// 1. Host check fails first (even on /health from remote IP)
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Host = "evil.example"
	req.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("remote health bad host code=%d want 400", rec.Code)
	}
	var env ErrorEnvelope
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.ErrorCode != "host_not_allowed" || env.Detail != "Host is not allowed" {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	// 2. Loopback /health bypasses host allowlist and IP allowlist
	req = httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Host = "localhost:9090"
	req.RemoteAddr = "127.0.0.1:50000"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback health code=%d want 200", rec.Code)
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: %v", rec.Header())
	}
	if rec.Header().Get("X-Correlation-ID") == "" {
		t.Fatal("missing X-Correlation-ID")
	}

	// 3. IP allowlist blocks non-health API
	req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.Host = "panel.example.com"
	req.RemoteAddr = "203.0.113.9:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("blocked ip code=%d want 403", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.ErrorCode != "ip_not_allowed" || env.Detail != "IP address is not allowed" {
		t.Fatalf("unexpected ip envelope: %+v", env)
	}

	// 4. CSRF check blocks cross-site state changes (before auth check)
	req = httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(`{}`))
	req.Host = "panel.example.com"
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("csrf code=%d want 403", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.ErrorCode != "csrf_rejected" || env.Detail != "CSRF origin check failed" {
		t.Fatalf("unexpected csrf envelope: %+v", env)
	}

	// 5. Missing cookie -> 401
	req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.Host = "panel.example.com"
	req.RemoteAddr = "10.1.2.3:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing cookie code=%d want 401", rec.Code)
	}

	// 6. Valid cookie -> 200 with Cache-Control private, no-store & Vary: Cookie
	tok, _, err := security.CreateAccessToken(cfg.AccessKey, 180, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.Host = "panel.example.com"
	req.RemoteAddr = "10.1.2.3:1234"
	req.AddCookie(&http.Cookie{Name: cfg.AccessKeyCookieName, Value: tok})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated code=%d want 200", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Cache-Control=%q want private, no-store", rec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Cookie") {
		t.Fatalf("Vary=%q missing Cookie", rec.Header().Get("Vary"))
	}

	// 7. Exempt /_app/ asset passes without cookie
	req = httptest.NewRequest(http.MethodGet, "/_app/immutable/entry.js", nil)
	req.Host = "panel.example.com"
	req.RemoteAddr = "10.1.2.3:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("exempt /_app/ code=%d want 200", rec.Code)
	}
}

func TestHSTSAndCSPNonceAndCachePreservation(t *testing.T) {
	t.Parallel()

	cfg := baseTestConfig()
	cfg.PublicOrigin = "https://panel.example.com"
	store := config.NewStore(cfg)

	h := AccessControl(store, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/image/test.png" {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/api/generate/job123/mask" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/image/test.png", nil)
	req.Host = "panel.example.com"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Strict-Transport-Security") != StrictTransportSecurity {
		t.Fatalf("expected HSTS header, got %q", rec.Header().Get("Strict-Transport-Security"))
	}
	if rec.Header().Get("Cache-Control") != "public, max-age=86400" {
		t.Fatalf("expected preserved Cache-Control, got %q", rec.Header().Get("Cache-Control"))
	}

	req = httptest.NewRequest(http.MethodGet, "/api/generate/job123/mask", nil)
	req.Host = "panel.example.com"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("expected preserved mask Cache-Control, got %q", rec.Header().Get("Cache-Control"))
	}

	html := `<html><script>alert(1)</script><script nonce="existing">ok()</script></html>`
	out := AddScriptNonce(html, "abc123")
	if !strings.Contains(out, `<script nonce="abc123">alert(1)</script>`) {
		t.Fatalf("nonce not injected: %s", out)
	}
	if !strings.Contains(out, `<script nonce="existing">ok()</script>`) {
		t.Fatalf("existing nonce modified: %s", out)
	}
}

func TestAddScriptNonceBytesMatchesStringVersion(t *testing.T) {
	t.Parallel()

	pages := []string{
		`<html><script>a()</script><script nonce="keep">b()</script></html>`,
		`<html><script src="/x.js"></script><script type="module" src="/y.js"></script></html>`,
		`<html><body>no scripts</body></html>`,
		``,
	}
	for _, page := range pages {
		want := AddScriptNonce(page, "n0nce")
		got := string(AddScriptNonceBytes([]byte(page), "n0nce"))
		if got != want {
			t.Fatalf("byte/string nonce mismatch:\n want %q\n  got %q", want, got)
		}
	}
}

type spyReaderFromWriter struct {
	header        http.Header
	status        int
	buf           bytes.Buffer
	readFromCalls int
}

func newSpyReaderFromWriter() *spyReaderFromWriter {
	return &spyReaderFromWriter{header: make(http.Header)}
}

func (s *spyReaderFromWriter) Header() http.Header         { return s.header }
func (s *spyReaderFromWriter) WriteHeader(status int)      { s.status = status }
func (s *spyReaderFromWriter) Write(p []byte) (int, error) { return s.buf.Write(p) }
func (s *spyReaderFromWriter) ReadFrom(r io.Reader) (int64, error) {
	s.readFromCalls++
	return s.buf.ReadFrom(r)
}

func TestAccessControlForwardsReaderFrom(t *testing.T) {
	t.Parallel()

	cfg := baseTestConfig()
	payload := []byte("image-bytes-payload")
	h := AccessControl(config.NewStore(cfg), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if _, err := io.Copy(w, struct{ io.Reader }{bytes.NewReader(payload)}); err != nil {
			t.Fatalf("io.Copy: %v", err)
		}
	}))

	spy := newSpyReaderFromWriter()
	req := httptest.NewRequest(http.MethodGet, "/api/image/test.png", nil)
	h.ServeHTTP(spy, req)

	if spy.readFromCalls != 1 {
		t.Fatalf("readFromCalls=%d want 1", spy.readFromCalls)
	}
	if !bytes.Equal(spy.buf.Bytes(), payload) {
		t.Fatalf("body=%q want %q", spy.buf.Bytes(), payload)
	}
	if spy.Header().Get("X-Correlation-ID") == "" {
		t.Fatal("expected X-Correlation-ID header")
	}
}
