package middleware

import (
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/security"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
)

func isCSRFSafeMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func isValidForwardedHost(value string) bool {
	if value == "" || len(value) > 255 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c <= 0x1f || c == 0x7f {
			return false
		}
	}
	return true
}

// NormalizeOrigin normalizes an http(s) origin string, stripping default ports (:80/:443).
func NormalizeOrigin(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return ""
	}
	portStr := u.Port()
	if portStr == "" && strings.Contains(u.Host, ":") && !strings.HasSuffix(u.Host, "]") {
		return ""
	}
	var port int
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 0 || p > 65535 {
			return ""
		}
		port = p
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	if portStr != "" && !((scheme == "http" && port == 80) || (scheme == "https" && port == 443)) {
		host = host + ":" + strconv.Itoa(port)
	}
	return scheme + "://" + host
}

// NormalizeHost validates and normalizes a Host or X-Forwarded-Host header value.
func NormalizeHost(value string) string {
	candidate := strings.TrimSpace(value)
	if !isValidForwardedHost(candidate) {
		return ""
	}
	u, err := url.Parse("//" + candidate)
	if err != nil {
		return ""
	}
	if u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	portStr := u.Port()
	if portStr == "" && strings.Contains(u.Host, ":") && !strings.HasSuffix(u.Host, "]") {
		return ""
	}
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 0 || p > 65535 {
			return ""
		}
		portStr = strconv.Itoa(p)
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	if portStr != "" {
		host = host + ":" + portStr
	}
	return host
}

func configuredPublicOrigin(cfg *config.Config) string {
	raw := strings.TrimSpace(cfg.PublicOrigin)
	if raw == "" {
		return ""
	}
	return NormalizeOrigin(raw)
}

func hasInvalidPublicOrigin(cfg *config.Config) bool {
	return strings.TrimSpace(cfg.PublicOrigin) != "" && configuredPublicOrigin(cfg) == ""
}

func hostHasPort(host string) bool {
	u, err := url.Parse("//" + host)
	if err != nil {
		return false
	}
	return u.Port() != ""
}

func addAllowedHost(allowed map[string]bool, host, scheme string) {
	if host == "" {
		return
	}
	allowed[host] = true
	if hostHasPort(host) {
		return
	}
	switch scheme {
	case "https":
		allowed[host+":443"] = true
	case "http":
		allowed[host+":80"] = true
	}
}

func configuredAllowedHosts(cfg *config.Config) map[string]bool {
	allowed := make(map[string]bool)
	for _, value := range validators.SplitAllowlist(cfg.AllowedHosts, ",") {
		if strings.Contains(value, "://") {
			if origin := NormalizeOrigin(value); origin != "" {
				if u, err := url.Parse(origin); err == nil {
					addAllowedHost(allowed, NormalizeHost(u.Host), u.Scheme)
				}
			}
		} else {
			addAllowedHost(allowed, NormalizeHost(value), "")
		}
	}
	if pub := configuredPublicOrigin(cfg); pub != "" {
		if u, err := url.Parse(pub); err == nil {
			addAllowedHost(allowed, NormalizeHost(u.Host), u.Scheme)
		}
	}
	return allowed
}

func hostAllowed(host string, d *RequestConfig) bool {
	if len(d.allowedHosts) == 0 && d.allowedHostsEntries > 0 {
		return false
	}
	return len(d.allowedHosts) == 0 || d.allowedHosts[host]
}

// requestAccessState caches per-request host/scheme/peer resolution so the
// host, HTTPS, and CSRF checks share a single parse of each header. It is
// built once per request, immutable afterwards, and safe to expose via context.
type requestAccessState struct {
	d *RequestConfig

	peerIP       string
	trustedProxy bool
	// loopbackHealth marks loopback /health probes (exempt from host checks).
	loopbackHealth bool

	rawHost  string
	normHost string

	fwdHostRaw  string
	normFwdHost string
	hasFwdHost  bool

	scheme    string
	fwdScheme string

	originComputed bool
	originValue    string
}

// resolveRequestAccess performs the one-pass host/scheme/peer resolution
// shared by RequestHostAllowed, GetRequestOrigin, RequestIsHTTPS, and
// CSRFOriginAllowed. All url.Parse work happens here, at most once.
func resolveRequestAccess(r *http.Request, d *RequestConfig) *requestAccessState {
	peer := security.ExtractRemoteIP(r.RemoteAddr)
	st := &requestAccessState{
		d:            d,
		peerIP:       peer,
		trustedProxy: security.IsTrustedProxy(peer, d.cfg.TrustProxyHeaders, d.Networks),
		scheme:       requestScheme(r),
	}
	st.loopbackHealth = isLoopbackHealthProbePeer(r.URL.Path, peer)
	st.rawHost = requestRawHost(r)
	st.normHost = NormalizeHost(st.rawHost)
	if st.trustedProxy {
		st.fwdHostRaw = firstForwardedHost(r)
		st.hasFwdHost = st.fwdHostRaw != ""
		if st.hasFwdHost {
			st.normFwdHost = NormalizeHost(st.fwdHostRaw)
		}
		if fwdProto := r.Header.Get("X-Forwarded-Proto"); fwdProto != "" {
			first, _, _ := strings.Cut(fwdProto, ",")
			trustedScheme := strings.ToLower(strings.TrimSpace(first))
			if trustedScheme == "http" || trustedScheme == "https" {
				st.fwdScheme = trustedScheme
			}
		}
	}
	return st
}

// hostCheck reports whether the request Host (and the trusted forwarded host)
// is allowed.
func (st *requestAccessState) hostCheck() (bool, string) {
	d := st.d
	if d.invalidPublicOrigin {
		return false, "PUBLIC_ORIGIN is invalid"
	}
	if st.loopbackHealth {
		return true, ""
	}
	if st.normHost == "" || !hostAllowed(st.normHost, d) {
		return false, "Host is not allowed"
	}
	if st.hasFwdHost && (st.normFwdHost == "" || !hostAllowed(st.normFwdHost, d)) {
		return false, "Forwarded host is not allowed"
	}
	return true, ""
}

// Origin resolves the canonical origin of the request, memoized per state.
func (st *requestAccessState) Origin() string {
	if st.originComputed {
		return st.originValue
	}
	st.originComputed = true
	st.originValue = st.computeOrigin()
	return st.originValue
}

func (st *requestAccessState) computeOrigin() string {
	d := st.d
	if d.publicOrigin != "" {
		return d.publicOrigin
	}
	host := st.normHost
	if host == "" {
		return ""
	}
	scheme := st.scheme
	if st.trustedProxy {
		if st.fwdScheme != "" {
			scheme = st.fwdScheme
		}
		if st.hasFwdHost {
			if st.normFwdHost == "" {
				return ""
			}
			host = st.normFwdHost
		}
	}
	return NormalizeOrigin(scheme + "://" + host)
}

// IsHTTPS reports whether the client reached the service over HTTPS.
func (st *requestAccessState) IsHTTPS() bool {
	return strings.HasPrefix(st.Origin(), "https://")
}

// Secrets returns the log-redaction secret values from the config snapshot.
func (st *requestAccessState) Secrets() []string {
	return st.d.Secrets
}

// csrfAllowed enforces CSRF validation on unsafe HTTP methods.
func (st *requestAccessState) csrfAllowed(r *http.Request) bool {
	d := st.d
	if !d.cfg.CSRFOriginCheckEnabled || isCSRFSafeMethod(r.Method) {
		return true
	}
	if ok, _ := st.hostCheck(); !ok {
		return false
	}
	expectedOrigin := st.Origin()
	if expectedOrigin == "" {
		return false
	}

	secFetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if secFetchSite == "same-origin" {
		return true
	}
	if secFetchSite == "cross-site" {
		return false
	}

	if origins, hasOrigin := r.Header["Origin"]; hasOrigin {
		origin := ""
		if len(origins) > 0 {
			origin = origins[0]
		}
		return NormalizeOrigin(origin) == expectedOrigin
	}

	if referer := r.Header.Get("Referer"); referer != "" {
		return NormalizeOrigin(referer) == expectedOrigin
	}

	return false
}

func firstForwardedHost(r *http.Request) string {
	raw := r.Header.Get("X-Forwarded-Host")
	if raw == "" {
		return ""
	}
	first, _, _ := strings.Cut(raw, ",")
	return strings.TrimSpace(first)
}

func isLoopbackHealthProbePeer(path, peer string) bool {
	if path != "/health" {
		return false
	}
	addr, err := netip.ParseAddr(peer)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

func requestRawHost(r *http.Request) string {
	if r.Host != "" {
		return r.Host
	}
	return r.URL.Host
}

// RequestHostAllowed validates Host and optional trusted X-Forwarded-Host against ALLOWED_HOSTS and PUBLIC_ORIGIN.
func RequestHostAllowed(r *http.Request, d *RequestConfig) (bool, string) {
	return resolveRequestAccess(r, d).hostCheck()
}

func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if r.URL.Scheme != "" {
		return strings.ToLower(r.URL.Scheme)
	}
	return "http"
}

// GetRequestOrigin resolves the canonical origin of the request.
func GetRequestOrigin(r *http.Request, d *RequestConfig) string {
	return resolveRequestAccess(r, d).Origin()
}

// RequestIsHTTPS returns true if the client reached the service over HTTPS.
func RequestIsHTTPS(r *http.Request, d *RequestConfig) bool {
	return resolveRequestAccess(r, d).IsHTTPS()
}

// CSRFOriginAllowed enforces CSRF validation on unsafe HTTP methods.
func CSRFOriginAllowed(r *http.Request, d *RequestConfig) bool {
	return resolveRequestAccess(r, d).csrfAllowed(r)
}
