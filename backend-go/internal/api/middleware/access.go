package middleware

import (
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/security"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
)

var (
	authExemptPaths = map[string]bool{
		"/":                  true,
		"/api/access":        true,
		"/api/access/status": true,
		"/favicon.ico":       true,
		"/favicon.svg":       true,
		"/health":            true,
	}
	authExemptPrefixes         = []string{"/_app/"}
	apiCacheControlPreservePfx = []string{"/api/image/", "/api/thumb/", "/api/download/"}
	generateJobMaskRe          = regexp.MustCompile(`^/api/generate/[^/]+/mask$`)
)

// IsAuthExempt reports whether path does not require the access cookie.
func IsAuthExempt(path string) bool {
	if authExemptPaths[path] {
		return true
	}
	for _, pfx := range authExemptPrefixes {
		if strings.HasPrefix(path, pfx) {
			return true
		}
	}
	return false
}

func preservesCacheControl(path string, status int, h http.Header) bool {
	if status >= 400 || h.Get("Cache-Control") == "" {
		return false
	}
	for _, pfx := range apiCacheControlPreservePfx {
		if strings.HasPrefix(path, pfx) {
			return true
		}
	}
	return generateJobMaskRe.MatchString(path)
}

type headerHookResponseWriter struct {
	w             http.ResponseWriter
	path          string
	correlationID string
	hsts          bool
	wroteHeader   bool
}

func (rw *headerHookResponseWriter) Header() http.Header {
	return rw.w.Header()
}

func (rw *headerHookResponseWriter) Unwrap() http.ResponseWriter {
	return rw.w
}

func (rw *headerHookResponseWriter) applyHooks(statusCode int) {
	if rw.wroteHeader {
		return
	}
	rw.wroteHeader = true
	h := rw.w.Header()

	preserve := preservesCacheControl(rw.path, statusCode, h)
	if statusCode >= 400 || (strings.HasPrefix(rw.path, "/api/") && !preserve) {
		h.Set("Cache-Control", "private, no-store")
		AddVaryCookie(h)
	} else if preserve {
		AddVaryCookie(h)
	} else if rw.path == "/" {
		h.Set("Cache-Control", "no-cache")
	}

	h.Set("X-Correlation-ID", rw.correlationID)
	ApplySecurityHeaders(h, rw.hsts)
}

func (rw *headerHookResponseWriter) WriteHeader(statusCode int) {
	rw.applyHooks(statusCode)
	rw.w.WriteHeader(statusCode)
}

func (rw *headerHookResponseWriter) Write(p []byte) (int, error) {
	if !rw.wroteHeader {
		rw.applyHooks(http.StatusOK)
	}
	return rw.w.Write(p)
}

func (rw *headerHookResponseWriter) Flush() {
	if !rw.wroteHeader {
		rw.applyHooks(http.StatusOK)
	}
	if f, ok := rw.w.(http.Flusher); ok {
		f.Flush()
	}
}

// AccessControlOption configures optional behavior of AccessControl middleware.
type AccessControlOption func(*accessControlConfig)

type accessControlConfig struct {
	nowFn     func() time.Time
	onMetrics func(durationMs float64)
}

// WithNowFunc injects a clock function for testing.
func WithNowFunc(fn func() time.Time) AccessControlOption {
	return func(c *accessControlConfig) {
		c.nowFn = fn
	}
}

// WithRequestMetricHook attaches a latency callback for http.request timing.
func WithRequestMetricHook(fn func(durationMs float64)) AccessControlOption {
	return func(c *accessControlConfig) {
		c.onMetrics = fn
	}
}

// AccessControl enforces Host validation, IP allowlist, CSRF origin check, access cookie auth,
// correlation IDs, Cache-Control rules, and security headers in Python's exact execution order.
func AccessControl(cfgStore *config.Store, logger *slog.Logger, opts ...AccessControlOption) func(http.Handler) http.Handler {
	acCfg := accessControlConfig{nowFn: time.Now}
	for _, opt := range opts {
		opt(&acCfg)
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started := time.Now()
			cfg := cfgStore.Load()
			networks := security.ParseTrustedProxyNetworks(cfg.TrustedProxyIPs)
			secrets := cfg.ActiveSecretValues()

			corrID := CorrelationIDFromContext(r.Context())
			if corrID == "" {
				corrID = utils.NewCorrelationID()
			}

			peerIP := security.ExtractRemoteIP(r.RemoteAddr)
			clientIP := security.ResolveClientIP(
				peerIP,
				r.Header.Get("X-Forwarded-For"),
				r.Header.Get("X-Real-IP"),
				cfg.TrustProxyHeaders,
				networks,
			)
			trustedProxy := security.IsTrustedProxy(peerIP, cfg.TrustProxyHeaders, networks)
			hsts := RequestIsHTTPS(r, cfg, networks)

			if ok, detail := RequestHostAllowed(r, cfg, networks); !ok {
				if logger != nil {
					logger.Warn("Rejected request: host check failed",
						slog.String("path", r.URL.Path),
						slog.String("client", clientIP),
						slog.String("detail", detail),
					)
				}
				WriteError(w, corrID, http.StatusBadRequest, "host_not_allowed", detail, nil, hsts, secrets...)
				return
			}

			if r.URL.Path != "/health" && !security.IsIPAllowed(clientIP, cfg.IPAllowlist) {
				if logger != nil {
					logger.Warn("Rejected request: ip not allowed",
						slog.String("path", r.URL.Path),
						slog.String("client", clientIP),
					)
				}
				WriteError(w, corrID, http.StatusForbidden, "ip_not_allowed", "IP address is not allowed", nil, hsts, secrets...)
				return
			}

			if !CSRFOriginAllowed(r, cfg, networks) {
				if logger != nil {
					logger.Warn("Rejected request: csrf check failed",
						slog.String("path", r.URL.Path),
						slog.String("client", clientIP),
					)
				}
				WriteError(w, corrID, http.StatusForbidden, "csrf_rejected", "CSRF origin check failed", nil, hsts, secrets...)
				return
			}

			if cfg.AccessKey != "" && !IsAuthExempt(r.URL.Path) {
				token := ""
				if c, err := r.Cookie(cfg.AccessKeyCookieName); err == nil {
					token = c.Value
				}
				if _, valid := security.VerifyAccessToken(cfg.AccessKey, token, acCfg.nowFn()); !valid {
					if logger != nil {
						logger.Warn("Rejected request: access key required",
							slog.String("path", r.URL.Path),
							slog.String("client", clientIP),
						)
					}
					WriteError(w, corrID, http.StatusUnauthorized, "authentication_required", "Access key required", nil, hsts, secrets...)
					return
				}
			}

			ctx := WithCorrelationID(r.Context(), corrID)
			ctx = WithClientIP(ctx, clientIP)
			ctx = WithTrustedProxy(ctx, trustedProxy)
			r = r.WithContext(ctx)

			hooked := &headerHookResponseWriter{
				w:             w,
				path:          r.URL.Path,
				correlationID: corrID,
				hsts:          hsts,
			}

			defer func() {
				if acCfg.onMetrics != nil {
					acCfg.onMetrics(float64(time.Since(started).Nanoseconds()) / 1e6)
				}
				if rec := recover(); rec != nil {
					if logger != nil {
						logger.Error("Unhandled panic in request handler",
							slog.String("path", r.URL.Path),
							slog.String("client", clientIP),
							slog.Any("panic", rec),
						)
					}
					if !hooked.wroteHeader {
						WriteError(w, corrID, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil, hsts, secrets...)
					}
				}
			}()

			next.ServeHTTP(hooked, r)
		})
	}
}

func isTrustedProxyWithNets(peerIP string, cfg *config.Config, networks []netip.Prefix) bool {
	return security.IsTrustedProxy(peerIP, cfg.TrustProxyHeaders, networks)
}
