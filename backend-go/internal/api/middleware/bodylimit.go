package middleware

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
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
	exactJSONRoutes = map[string]bool{
		"POST /api/access":                              true,
		"POST /api/agent/conversations":                 true,
		"POST /api/assistant/edit/plan":                 true,
		"POST /api/assistant/gallery/batch/analyze":     true,
		"POST /api/assistant/generate/recommend-params": true,
		"POST /api/assistant/health":                    true,
		"POST /api/assistant/models":                    true,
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
		isGenerateRestorePath(path)
}

// isGenerateRestorePath matches /api/generate/{id}/markup/restore and
// /api/generate/{id}/mask/restore with plain string checks; a regex on this
// per-request path is unnecessary.
func isGenerateRestorePath(path string) bool {
	const prefix = "/api/generate/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	rest := path[len(prefix):]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return false
	}
	tail := rest[slash+1:]
	return tail == "markup/restore" || tail == "mask/restore"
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

// bodyLimitStateKey carries the buffered JSON body and pre-verified config snapshot
// in one context entry so BodyLimit does not stack multiple context values per request.
type bodyLimitStateKey struct{}

type bodyLimitState struct {
	body        []byte
	hasBody     bool
	verifiedCfg *config.Config
}

var bodyReadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

// WithBufferedJSONBody records the already-read JSON request body on ctx so the
// handler can decode it without copying the stream a second time.
func WithBufferedJSONBody(ctx context.Context, body []byte) context.Context {
	st, _ := ctx.Value(bodyLimitStateKey{}).(bodyLimitState)
	st.body = body
	st.hasBody = true
	return context.WithValue(ctx, bodyLimitStateKey{}, st)
}

// BufferedJSONBody returns the body buffered by the body-limit middleware.
func BufferedJSONBody(ctx context.Context) ([]byte, bool) {
	st, ok := ctx.Value(bodyLimitStateKey{}).(bodyLimitState)
	if !ok || !st.hasBody {
		return nil, false
	}
	return st.body, true
}

func verifiedAccessConfigFromContext(ctx context.Context) *config.Config {
	st, ok := ctx.Value(bodyLimitStateKey{}).(bodyLimitState)
	if !ok {
		return nil
	}
	return st.verifiedCfg
}

func readBoundedJSONBody(
	ctx context.Context,
	w http.ResponseWriter,
	body io.ReadCloser,
	contentLength int64,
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
		bufPtr := bodyReadBufPool.Get().(*[]byte)
		defer bodyReadBufPool.Put(bufPtr)
		tmp := *bufPtr

		var buf bytes.Buffer
		firstRead := true
		for {
			if !firstRead {
				now = time.Now()
				stepDeadline := minTime(now.Add(idleTimeout), totalDeadline)
				if !stepDeadline.After(now) {
					return nil, http.StatusRequestTimeout, "Request body read timed out"
				}
				_ = rc.SetReadDeadline(stepDeadline)
			}
			firstRead = false
			n, rerr := body.Read(tmp)
			if n > 0 {
				if int64(buf.Len()+n) > maxBytes {
					return nil, http.StatusRequestEntityTooLarge, "Request body too large"
				}
				if buf.Len() == 0 && rerr == io.EOF {
					out := make([]byte, n)
					copy(out, tmp[:n])
					return out, 0, ""
				}
				if buf.Cap() == 0 && contentLength > int64(n) && contentLength <= maxBytes {
					buf.Grow(int(contentLength))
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
		bufPtr := bodyReadBufPool.Get().(*[]byte)
		defer bodyReadBufPool.Put(bufPtr)
		tmp := *bufPtr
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
	if contentLength > 0 && contentLength <= maxBytes {
		buf.Grow(int(contentLength))
	}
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

			var verifiedCfg *config.Config
			if jsonBody && needsAccessTokenForBodyLimit(cfg, path) {
				if !hasValidAccessTokenForBodyLimit(cfg, r, acCfg.nowFn()) {
					next.ServeHTTP(w, r)
					return
				}
				verifiedCfg = cfg
			}

			if jsonBody && r.Body != nil {
				idle := time.Duration(cfg.RequestBodyIdleTimeoutSeconds * float64(time.Second))
				total := time.Duration(cfg.RequestBodyTotalTimeoutSeconds * float64(time.Second))
				buffered, errStatus, errDetail := readBoundedJSONBody(r.Context(), w, r.Body, r.ContentLength, maxBytes, idle, total)
				if errStatus != 0 {
					WriteBodyLimitError(w, errStatus, errDetail)
					return
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(buffered))
				r.ContentLength = int64(len(buffered))
				r = r.WithContext(context.WithValue(r.Context(), bodyLimitStateKey{}, bodyLimitState{
					body:        buffered,
					hasBody:     true,
					verifiedCfg: verifiedCfg,
				}))
				next.ServeHTTP(w, r)
				return
			}

			if verifiedCfg != nil {
				r = r.WithContext(context.WithValue(r.Context(), bodyLimitStateKey{}, bodyLimitState{
					verifiedCfg: verifiedCfg,
				}))
			}

			if r.Body != nil {
				r.Body = &limitedReadCloser{rc: r.Body, maxBytes: maxBytes}
			}
			next.ServeHTTP(w, r)
		})
	}
}
