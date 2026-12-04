package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/security"
)

const (
	maxEditSourceImages             = 16
	editMultipartMetadataOverhead   = 1024 * 1024
	maxEditMaskBytes                = 4 * 1024 * 1024
	editInputLimitBytes             = 50 * 1024 * 1024
	assistantImageMultipartOverhead = 64 * 1024
)

// ErrBodyTooLarge is returned by the streaming body limiter when a non-JSON body exceeds its route limit.
var ErrBodyTooLarge = errors.New("request body too large")

var (
	markupRestoreRe = regexp.MustCompile(`^/api/generate/[^/]+/markup/restore$`)
	maskRestoreRe   = regexp.MustCompile(`^/api/generate/[^/]+/mask/restore$`)

	exactJSONRoutes = map[string]bool{
		"POST /api/access":                              true,
		"POST /api/agent/conversations":                 true,
		"POST /api/assistant/edit/plan":                 true,
		"POST /api/assistant/gallery/batch/analyze":     true,
		"POST /api/assistant/generate/recommend-params": true,
		"POST /api/assistant/health":                    true,
		"POST /api/assistant/prompt/check":              true,
		"POST /api/assistant/prompt/rewrite":            true,
		"POST /api/assistant/prompt/variants":           true,
		"POST /api/gallery/batch/delete":                true,
		"POST /api/gallery/batch/download":              true,
		"PATCH /api/gallery/batch/favorite":             true,
		"POST /api/gallery/batch/nodeimage-upload":      true,
		"POST /api/gallery/batch/selection-tokens":      true,
		"POST /api/gallery/collections":                 true,
		"PUT /api/gallery/collections/order":            true,
		"POST /api/gallery/export-jobs":                 true,
		"POST /api/gallery/search":                      true,
		"POST /api/gallery/sync-jobs":                   true,
		"POST /api/gallery/thumbnails/status":           true,
		"POST /api/generate":                            true,
		"POST /api/prompt-snippets":                     true,
		"POST /api/prompt-snippets/search":              true,
		"POST /api/prompt/optimize":                     true,
		"POST /api/prompt/optimizer-health":             true,
		"POST /api/prompt/optimizer-system-prompt":      true,
		"POST /api/settings":                            true,
		"PUT /api/settings/overall-config":              true,
		"POST /api/settings/presets":                    true,
		"POST /api/settings/presets/export":             true,
		"POST /api/settings/presets/import":             true,
		"POST /api/settings/presets/import/preview":     true,
		"PUT /api/settings/presets/order":               true,
		"POST /api/settings/provider-mapping/validate":  true,
		"POST /api/settings/r2/health":                  true,
	}

	paramJSONRouteRegexes = []*regexp.Regexp{
		regexp.MustCompile(`^PATCH /api/agent/conversations/[^/]+$`),
		regexp.MustCompile(`^PATCH /api/agent/conversations/[^/]+/branch$`),
		regexp.MustCompile(`^POST /api/agent/conversations/[^/]+/turns$`),
		regexp.MustCompile(`^POST /api/assistant/jobs/[^/]+/diagnose$`),
		regexp.MustCompile(`^PATCH /api/gallery/collections/[^/]+$`),
		regexp.MustCompile(`^POST /api/gallery/collections/[^/]+/items$`),
		regexp.MustCompile(`^PUT /api/gallery/collections/[^/]+/items/order$`),
		regexp.MustCompile(`^POST /api/gallery/collections/[^/]+/items/remove$`),
		regexp.MustCompile(`^PATCH /api/gallery/[^/]+/favorite$`),
		regexp.MustCompile(`^PATCH /api/prompt-snippets/[^/]+$`),
		regexp.MustCompile(`^POST /api/settings/presets/[^/]+/health$`),
	}
)

func isKnownJSONRoute(method, path string) bool {
	key := strings.ToUpper(method) + " " + path
	if exactJSONRoutes[key] {
		return true
	}
	for _, re := range paramJSONRouteRegexes {
		if re.MatchString(key) {
			return true
		}
	}
	return false
}

func isBodylessMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

// IsJSONContentType reports whether contentType is application/json or *+json.
func IsJSONContentType(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

func matchesSegmentPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func isFormOrMultipartPath(path string) bool {
	return matchesSegmentPrefix(path, "/api/import") ||
		matchesSegmentPrefix(path, "/api/assistant/image/prompt") ||
		matchesSegmentPrefix(path, "/api/edits") ||
		markupRestoreRe.MatchString(path) ||
		maskRestoreRe.MatchString(path)
}

// MaxBodyForPath computes the per-route body size cap matching backend/app/api/body_limit.py.
func MaxBodyForPath(cfg *config.Config, path, contentType string) int64 {
	mb := int64(1024 * 1024)
	if matchesSegmentPrefix(path, "/api/import") {
		return int64(cfg.ImportArchiveMaxMB) * mb
	}
	if matchesSegmentPrefix(path, "/api/assistant/image/prompt") {
		return int64(cfg.MaxFileSizeMB)*mb + assistantImageMultipartOverhead
	}
	if matchesSegmentPrefix(path, "/api/edits") {
		fileBytes := int64(cfg.MaxFileSizeMB) * mb
		return fileBytes*maxEditSourceImages +
			maxEditMaskBytes +
			min(fileBytes, editInputLimitBytes-1) +
			editMultipartMetadataOverhead
	}
	if IsJSONContentType(contentType) {
		return int64(cfg.MaxJSONBodyMB) * mb
	}
	return int64(cfg.MaxFileSizeMB) * mb
}

func needsAccessTokenForBodyLimit(cfg *config.Config, path string) bool {
	return cfg.AccessKey != "" && !IsAuthExempt(path)
}

func hasValidAccessTokenForBodyLimit(cfg *config.Config, r *http.Request, now time.Time) bool {
	c, err := r.Cookie(cfg.AccessKeyCookieName)
	if err != nil {
		return false
	}
	_, ok := security.VerifyAccessToken(cfg.AccessKey, c.Value, now)
	return ok
}

type limitedReadCloser struct {
	rc       io.ReadCloser
	maxBytes int64
	total    int64
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	n, err := l.rc.Read(p)
	l.total += int64(n)
	if l.total > l.maxBytes {
		return n, ErrBodyTooLarge
	}
	return n, err
}

func (l *limitedReadCloser) Close() error {
	return l.rc.Close()
}

type readChunk struct {
	data []byte
	err  error
}

// bufferedJSONBodyKey carries the body-limit middleware's fully buffered JSON
// request body down to the handler.
type bufferedJSONBodyKey struct{}

// WithBufferedJSONBody records the already-read JSON request body on ctx so the
// handler can decode it without copying the stream a second time.
func WithBufferedJSONBody(ctx context.Context, body []byte) context.Context {
	return context.WithValue(ctx, bufferedJSONBodyKey{}, body)
}

// BufferedJSONBody returns the body buffered by the body-limit middleware.
func BufferedJSONBody(ctx context.Context) ([]byte, bool) {
	body, ok := ctx.Value(bufferedJSONBodyKey{}).([]byte)
	return body, ok
}

func readBoundedJSONBody(
	ctx context.Context,
	w http.ResponseWriter,
	body io.ReadCloser,
	maxBytes int64,
	idleTimeout time.Duration,
	totalTimeout time.Duration,
) ([]byte, int, string) {
	if idleTimeout <= 0 {
		idleTimeout = 15 * time.Second
	}
	if totalTimeout <= 0 {
		totalTimeout = 60 * time.Second
	}

	rc := http.NewResponseController(w)
	now := time.Now()
	totalDeadline := now.Add(totalTimeout)

	// Fast native path when underlying ResponseWriter supports SetReadDeadline.
	if err := rc.SetReadDeadline(minTime(now.Add(idleTimeout), totalDeadline)); err == nil {
		defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		var buf bytes.Buffer
		tmp := make([]byte, 32*1024)
		for {
			stepDeadline := minTime(time.Now().Add(idleTimeout), totalDeadline)
			if !stepDeadline.After(time.Now()) {
				return nil, http.StatusRequestTimeout, "Request body read timed out"
			}
			_ = rc.SetReadDeadline(stepDeadline)
			n, rerr := body.Read(tmp)
			if n > 0 {
				if int64(buf.Len()+n) > maxBytes {
					return nil, http.StatusRequestEntityTooLarge, "Request body too large"
				}
				buf.Write(tmp[:n])
			}
			if rerr == io.EOF {
				return buf.Bytes(), 0, ""
			}
			if rerr != nil {
				var netErr interface{ Timeout() bool }
				if errors.As(rerr, &netErr) && netErr.Timeout() {
					return nil, http.StatusRequestTimeout, "Request body read timed out"
				}
				if errors.Is(rerr, context.DeadlineExceeded) {
					return nil, http.StatusRequestTimeout, "Request body read timed out"
				}
				return nil, http.StatusBadRequest, "Malformed request body"
			}
		}
	}

	// Fallback path for non-deadline ResponseWriters (e.g., httptest.ResponseRecorder).
	ch := make(chan readChunk, 1)
	done := make(chan struct{})
	go func() {
		defer close(ch)
		tmp := make([]byte, 32*1024)
		for {
			n, rerr := body.Read(tmp)
			var cp []byte
			if n > 0 {
				cp = make([]byte, n)
				copy(cp, tmp[:n])
			}
			select {
			case ch <- readChunk{data: cp, err: rerr}:
			case <-done:
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	var buf bytes.Buffer
	totalTimer := time.NewTimer(totalTimeout)
	defer totalTimer.Stop()
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			close(done)
			_ = body.Close()
			return nil, http.StatusRequestTimeout, "Request body read timed out"
		case <-totalTimer.C:
			close(done)
			_ = body.Close()
			return nil, http.StatusRequestTimeout, "Request body read timed out"
		case <-idleTimer.C:
			close(done)
			_ = body.Close()
			return nil, http.StatusRequestTimeout, "Request body read timed out"
		case chunk, ok := <-ch:
			if !ok {
				return buf.Bytes(), 0, ""
			}
			if len(chunk.data) > 0 {
				if int64(buf.Len()+len(chunk.data)) > maxBytes {
					close(done)
					_ = body.Close()
					return nil, http.StatusRequestEntityTooLarge, "Request body too large"
				}
				buf.Write(chunk.data)
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idleTimeout)
			}
			if chunk.err == io.EOF {
				return buf.Bytes(), 0, ""
			}
			if chunk.err != nil {
				return nil, http.StatusBadRequest, "Malformed request body"
			}
		}
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// BodyLimit enforces per-route request body size caps and bounded JSON body idle/total timeouts.
func BodyLimit(cfgStore *config.Store, opts ...AccessControlOption) func(http.Handler) http.Handler {
	acCfg := accessControlConfig{nowFn: time.Now}
	for _, opt := range opts {
		opt(&acCfg)
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cfg := cfgStore.Load()
			path := r.URL.Path
			ct := r.Header.Get("Content-Type")
			maxBytes := MaxBodyForPath(cfg, path, ct)
			jsonBody := false

			if !isBodylessMethod(r.Method) && !isFormOrMultipartPath(path) {
				if IsJSONContentType(ct) || isKnownJSONRoute(r.Method, path) {
					maxBytes = int64(cfg.MaxJSONBodyMB) * 1024 * 1024
					jsonBody = true
				}
			}

			if r.ContentLength > maxBytes {
				WriteBodyLimitError(w, http.StatusRequestEntityTooLarge, "Request body too large")
				return
			}

			if jsonBody && needsAccessTokenForBodyLimit(cfg, path) && !hasValidAccessTokenForBodyLimit(cfg, r, acCfg.nowFn()) {
				next.ServeHTTP(w, r)
				return
			}

			if jsonBody && r.Body != nil {
				idle := time.Duration(cfg.RequestBodyIdleTimeoutSeconds * float64(time.Second))
				total := time.Duration(cfg.RequestBodyTotalTimeoutSeconds * float64(time.Second))
				buffered, errStatus, errDetail := readBoundedJSONBody(r.Context(), w, r.Body, maxBytes, idle, total)
				if errStatus != 0 {
					WriteBodyLimitError(w, errStatus, errDetail)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(buffered))
				r.ContentLength = int64(len(buffered))
				r = r.WithContext(WithBufferedJSONBody(r.Context(), buffered))
				next.ServeHTTP(w, r)
				return
			}

			if r.Body != nil {
				r.Body = &limitedReadCloser{rc: r.Body, maxBytes: maxBytes}
			}
			next.ServeHTTP(w, r)
		})
	}
}
