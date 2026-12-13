package middleware

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/httpnegotiate"
)

const DefaultGZipMinimumSize = 1024

var (
	gzipBypassPaths = map[string]bool{
		"/api/download-all": true,
	}
	gzipBypassPrefixes = []string{
		"/api/image/",
		"/api/thumb/",
		"/api/download/",
	}
	gzipTextContentTypes = map[string]bool{
		"application/javascript":    true,
		"application/json":          true,
		"application/manifest+json": true,
		"application/problem+json":  true,
		"application/xhtml+xml":     true,
		"application/xml":           true,
		"image/svg+xml":             true,
	}
	gzipBinaryContentTypes = map[string]bool{
		"application/gzip":         true,
		"application/octet-stream": true,
		"application/pdf":          true,
		"application/zip":          true,
	}
)

// IsGZipTextContentType matches compression._is_gzip_text_content_type.
func IsGZipTextContentType(value string) bool {
	ct, _, _ := strings.Cut(value, ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "" || ct == "text/event-stream" {
		return false
	}
	if gzipBinaryContentTypes[ct] {
		return false
	}
	if ct == "image/svg+xml" {
		return true
	}
	if strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "audio/") || strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "font/") {
		return false
	}
	return strings.HasPrefix(ct, "text/") ||
		gzipTextContentTypes[ct] ||
		strings.HasSuffix(ct, "+json") ||
		strings.HasSuffix(ct, "+xml")
}

func isGZipBypassPath(path string) bool {
	if gzipBypassPaths[path] {
		return true
	}
	for _, pfx := range gzipBypassPrefixes {
		if strings.HasPrefix(path, pfx) {
			return true
		}
	}
	return false
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(nil, gzip.DefaultCompression)
		return w
	},
}

type gzipMode int

const (
	gzipModePending gzipMode = iota
	gzipModePassthrough
	gzipModeActive
)

type gzipResponseWriter struct {
	w           http.ResponseWriter
	minSize     int
	mode        gzipMode
	statusCode  int
	wroteHeader bool
	buf         *bytes.Buffer
	gz          *gzip.Writer
}

// gzipBufferPool recycles the pre-compression staging buffer, which otherwise
// allocates a fresh backing array for every response that reaches minimumSize.
var gzipBufferPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

type writerOnly struct {
	io.Writer
}

func (g *gzipResponseWriter) Header() http.Header {
	return g.w.Header()
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.w
}

func (g *gzipResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.mode == gzipModePassthrough {
		if rf, ok := g.w.(io.ReaderFrom); ok {
			return rf.ReadFrom(src)
		}
		return io.Copy(writerOnly{g.w}, src)
	}
	return io.Copy(writerOnly{g}, src)
}

func (g *gzipResponseWriter) shouldBypassHeaders(statusCode int) bool {
	h := g.w.Header()
	if h.Get("Content-Encoding") != "" {
		return true
	}
	if statusCode == http.StatusPartialContent || statusCode == http.StatusNoContent || statusCode == http.StatusNotModified {
		return true
	}
	return !IsGZipTextContentType(h.Get("Content-Type"))
}

func (g *gzipResponseWriter) WriteHeader(statusCode int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	g.statusCode = statusCode

	if g.shouldBypassHeaders(statusCode) {
		g.mode = gzipModePassthrough
		g.w.WriteHeader(statusCode)
		return
	}
	if statusCode >= 100 && statusCode < 200 {
		g.mode = gzipModePassthrough
		g.w.WriteHeader(statusCode)
	}
}

func (g *gzipResponseWriter) commitGZip() error {
	g.mode = gzipModeActive
	if g.statusCode == 0 {
		g.statusCode = http.StatusOK
	}
	h := g.w.Header()
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	addVaryToken(h, "Accept-Encoding")
	g.w.WriteHeader(g.statusCode)

	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.w)
	g.gz = gz
	if g.buf.Len() > 0 {
		_, err := gz.Write(g.buf.Bytes())
		g.buf.Reset()
		return err
	}
	return nil
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	switch g.mode {
	case gzipModePassthrough:
		return g.w.Write(p)
	case gzipModeActive:
		return g.gz.Write(p)
	default:
		// Pending decision until we hit minSize or finish.
		if g.buf.Len()+len(p) < g.minSize {
			return g.buf.Write(p)
		}
		if err := g.commitGZip(); err != nil {
			return 0, err
		}
		n, err := g.gz.Write(p)
		return n, err
	}
}

func (g *gzipResponseWriter) Flush() {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	switch g.mode {
	case gzipModePassthrough:
		if f, ok := g.w.(http.Flusher); ok {
			f.Flush()
		}
	case gzipModeActive:
		if g.gz != nil {
			_ = g.gz.Flush()
		}
		if f, ok := g.w.(http.Flusher); ok {
			f.Flush()
		}
	case gzipModePending:
		// Do not downgrade eligible compressible text responses to passthrough on Flush();
		// ReverseProxy calls Flush() immediately via maxLatencyWriter before/between chunks.
		// Non-compressible / SSE responses already entered gzipModePassthrough in WriteHeader.
	}
}

func (g *gzipResponseWriter) finish() {
	switch g.mode {
	case gzipModePending:
		if !g.wroteHeader {
			return
		}
		if g.statusCode == 0 {
			g.statusCode = http.StatusOK
		}
		h := g.w.Header()
		if g.buf.Len() > 0 && h.Get("Content-Length") == "" {
			h.Set("Content-Length", strconv.Itoa(g.buf.Len()))
		}
		g.w.WriteHeader(g.statusCode)
		if g.buf.Len() > 0 {
			_, _ = g.w.Write(g.buf.Bytes())
		}
	case gzipModeActive:
		if g.gz != nil {
			_ = g.gz.Close()
			g.gz.Reset(nil)
			gzipWriterPool.Put(g.gz)
			g.gz = nil
		}
	}
	if g.buf != nil {
		g.buf.Reset()
		gzipBufferPool.Put(g.buf)
		g.buf = nil
	}
}

// TextOnlyGZip compresses eligible textual responses >= minimumSize while passing through SSE,
// 206 partial content, pre-encoded responses, and binary/download paths without buffering.
func TextOnlyGZip(minimumSize int) func(http.Handler) http.Handler {
	if minimumSize <= 0 {
		minimumSize = DefaultGZipMinimumSize
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// P2-3: shared quality-aware parsing replaces the substring
			// check, so `gzip;q=0`, casing and wildcard headers agree with
			// the static router's negotiation.
			_, ok := httpnegotiate.AcceptableEncodings(r.Header.Get("Accept-Encoding"))
			if isGZipBypassPath(r.URL.Path) || !ok {
				next.ServeHTTP(w, r)
				return
			}

			gw := &gzipResponseWriter{
				w:       w,
				minSize: minimumSize,
				mode:    gzipModePending,
				buf:     gzipBufferPool.Get().(*bytes.Buffer),
			}
			defer gw.finish()
			next.ServeHTTP(gw, r)
		})
	}
}
