package middleware

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func TestMaxBodyForPathMatchesWholeSegmentsOnly(t *testing.T) {
	t.Parallel()

	cfg := baseTestConfig()
	importLimit := int64(cfg.ImportArchiveMaxMB) * 1024 * 1024

	if got := MaxBodyForPath(cfg, "/api/import", ""); got != importLimit {
		t.Fatalf("/api/import=%d want %d", got, importLimit)
	}
	if got := MaxBodyForPath(cfg, "/api/import/", ""); got != importLimit {
		t.Fatalf("/api/import/=%d want %d", got, importLimit)
	}
	if got := MaxBodyForPath(cfg, "/api/imports", "application/json"); got != int64(cfg.MaxJSONBodyMB)*1024*1024 {
		t.Fatalf("/api/imports json=%d", got)
	}
	if got := MaxBodyForPath(cfg, "/api/importer", ""); got == importLimit {
		t.Fatalf("/api/importer matched /api/import prefix unexpectedly")
	}
}

func TestBodyLimitJSONTimeoutAndOversizeAndAuthBypass(t *testing.T) {
	t.Parallel()

	cfg := baseTestConfig()
	cfg.RequestBodyIdleTimeoutSeconds = 0.05
	cfg.RequestBodyTotalTimeoutSeconds = 0.2
	store := config.NewStore(cfg)

	// 1. Stalled JSON body -> 408
	pr, pw := io.Pipe()
	defer pw.Close()
	h := BodyLimit(store)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("stalled request must not reach downstream handler")
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/settings", pr)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestTimeout {
		t.Fatalf("stalled json code=%d want 408 (body=%s)", rec.Code, rec.Body.String())
	}

	// 2. Oversized JSON body (chunked / ContentLength=-1) -> 413
	oversized := bytes.Repeat([]byte("a"), cfg.MaxJSONBodyMB*1024*1024+16)
	req = httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewReader(oversized))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized json code=%d want 413", rec.Code)
	}

	// 2b. Known JSON route rejects >1MB even with text/plain or empty Content-Type
	for _, ct := range []string{"", "text/plain", "application/octet-stream", "application/json"} {
		req = httptest.NewRequest(http.MethodPost, "/api/agent/conversations", bytes.NewReader(oversized))
		req.ContentLength = -1
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("known json route ct=%q code=%d want 413", ct, rec.Code)
		}
	}

	// 3. Unauthenticated JSON body is NOT buffered
	cfgAuth := baseTestConfig()
	cfgAuth.AllowUnauthenticated = false
	cfgAuth.AccessKey = "secret-key"
	storeAuth := config.NewStore(cfgAuth)
	pr2, pw2 := io.Pipe()
	defer pw2.Close()
	reached := false
	hAuth := BodyLimit(storeAuth)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusUnauthorized)
	}))
	req = httptest.NewRequest(http.MethodPost, "/api/settings", pr2)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		hAuth.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-done:
		if !reached {
			t.Fatal("expected downstream handler called without reading unauthenticated body")
		}
	case <-time.After(time.Second):
		t.Fatal("unauthenticated request blocked reading body")
	}

	// 4. Streaming non-JSON body enforces limit via ErrBodyTooLarge
	cfgSmall := baseTestConfig()
	cfgSmall.MaxFileSizeMB = 1
	storeSmall := config.NewStore(cfgSmall)
	var readErr error
	hStream := BodyLimit(storeSmall)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, readErr = io.ReadAll(r.Body)
		if errors.Is(readErr, ErrBodyTooLarge) {
			WriteBodyLimitError(w, http.StatusRequestEntityTooLarge, "Request body too large")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	req = httptest.NewRequest(http.MethodPost, "/api/assistant/image/prompt", strings.NewReader(strings.Repeat("x", 2*1024*1024)))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "multipart/form-data; boundary=abc")
	rec = httptest.NewRecorder()
	hStream.ServeHTTP(rec, req)
	if !errors.Is(readErr, ErrBodyTooLarge) || rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("streaming limit failed: err=%v code=%d", readErr, rec.Code)
	}
}
