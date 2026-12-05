package middleware

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTextOnlyGZipCompressesEligibleTextAndPreservesSmall(t *testing.T) {
	t.Parallel()

	largeBody := bytes.Repeat([]byte("compressible text "), 100)
	mw := TextOnlyGZip(DefaultGZipMinimumSize)

	for _, ct := range []string{"text/plain", "application/json", "image/svg+xml"} {
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Vary", "Cookie")
			_, _ = w.Write(largeBody)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s: Content-Encoding=%q want gzip", ct, rec.Header().Get("Content-Encoding"))
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") || !strings.Contains(rec.Header().Get("Vary"), "Cookie") {
			t.Fatalf("%s: Vary=%q missing Accept-Encoding or Cookie", ct, rec.Header().Get("Vary"))
		}
		zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("%s: gzip.NewReader: %v", ct, err)
		}
		decoded, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil || !bytes.Equal(decoded, largeBody) {
			t.Fatalf("%s: decompressed mismatch (err=%v)", ct, err)
		}
	}

	// Small response < 1024 bytes is NOT compressed
	smallHandler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	smallHandler.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("small body unexpectedly compressed: %q", rec.Header().Get("Content-Encoding"))
	}
	if rec.Body.String() != `{"ok":true}` {
		t.Fatalf("small body=%q", rec.Body.String())
	}
}

func TestTextOnlyGZipBypassesSSEAndBinaryAndPaths(t *testing.T) {
	t.Parallel()

	mw := TextOnlyGZip(32)
	large := bytes.Repeat([]byte("0123456789"), 30)

	cases := []struct {
		name        string
		path        string
		status      int
		contentType string
		encoding    string
	}{
		{"sse", "/api/generate/1/events", http.StatusOK, "text/event-stream; charset=utf-8", ""},
		{"png", "/response", http.StatusOK, "image/png", ""},
		{"zip", "/response", http.StatusOK, "application/zip", ""},
		{"206", "/response", http.StatusPartialContent, "text/plain", ""},
		{"preencoded", "/response", http.StatusOK, "text/plain", "gzip"},
		{"image_path", "/api/image/a.png", http.StatusOK, "text/plain", ""},
		{"thumb_path", "/api/thumb/a.webp", http.StatusOK, "text/plain", ""},
		{"download_path", "/api/download/a.txt", http.StatusOK, "text/plain", ""},
		{"download_all", "/api/download-all", http.StatusOK, "text/plain", ""},
	}

	for _, tc := range cases {
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.contentType != "" {
				w.Header().Set("Content-Type", tc.contentType)
			}
			if tc.encoding != "" {
				w.Header().Set("Content-Encoding", tc.encoding)
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write(large)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}))

		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if tc.encoding == "" && rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("%s: unexpected Content-Encoding=%q", tc.name, rec.Header().Get("Content-Encoding"))
		}
		if !rec.Flushed && tc.name == "sse" {
			t.Fatalf("%s: expected immediate Flush()", tc.name)
		}
		if !bytes.Equal(rec.Body.Bytes(), large) {
			t.Fatalf("%s: body modified", tc.name)
		}
	}
}

func TestTextOnlyGZipReaderFromPassthroughAndCompressed(t *testing.T) {
	t.Parallel()

	mw := TextOnlyGZip(32)
	payload := bytes.Repeat([]byte("binary-or-text-segment-"), 20)

	for _, tc := range []struct {
		name        string
		status      int
		contentType string
		encoding    string
	}{
		{"zip_200", http.StatusOK, "application/zip", ""},
		{"partial_206", http.StatusPartialContent, "text/plain", ""},
		{"preencoded_br", http.StatusOK, "text/plain", "br"},
	} {
		h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", tc.contentType)
			if tc.encoding != "" {
				w.Header().Set("Content-Encoding", tc.encoding)
			}
			w.WriteHeader(tc.status)
			if _, err := io.Copy(w, struct{ io.Reader }{bytes.NewReader(payload)}); err != nil {
				t.Fatalf("%s: io.Copy: %v", tc.name, err)
			}
		}))

		spy := newSpyReaderFromWriter()
		req := httptest.NewRequest(http.MethodGet, "/response", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		h.ServeHTTP(spy, req)

		if spy.readFromCalls != 1 {
			t.Fatalf("%s: readFromCalls=%d want 1", tc.name, spy.readFromCalls)
		}
		if !bytes.Equal(spy.buf.Bytes(), payload) {
			t.Fatalf("%s: payload mismatch", tc.name)
		}
	}

	// Compressible text stream using io.Copy must compress properly without infinite ReadFrom recursion.
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if _, err := io.Copy(w, struct{ io.Reader }{bytes.NewReader(payload)}); err != nil {
			t.Fatalf("text io.Copy: %v", err)
		}
	}))
	spy := newSpyReaderFromWriter()
	req := httptest.NewRequest(http.MethodGet, "/response", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	h.ServeHTTP(spy, req)

	if spy.readFromCalls != 0 {
		t.Fatalf("compressed response called ReadFrom %d times, want 0", spy.readFromCalls)
	}
	if spy.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", spy.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(spy.buf.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	decoded, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || !bytes.Equal(decoded, payload) {
		t.Fatalf("compressed payload mismatch: err=%v", err)
	}
}
