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

func hostAllowed(host string, cfg *config.Config) bool {
	allowed := configuredAllowedHosts(cfg)
	hasConfigured := len(validators.SplitAllowlist(cfg.AllowedHosts, ",")) > 0
	if len(allowed) == 0 && hasConfigured {
		return false
	}
	return len(allowed) == 0 || allowed[host]
}

func isTrustedProxyRequest(r *http.Request, cfg *config.Config, networks []netip.Prefix) bool {
	peer := security.ExtractRemoteIP(r.RemoteAddr)
	return security.IsTrustedProxy(peer, cfg.TrustProxyHeaders, networks)
}

func firstForwardedHost(r *http.Request) string {
	raw := r.Header.Get("X-Forwarded-Host")
	if raw == "" {
		return ""
	}
	first, _, _ := strings.Cut(raw, ",")
	return strings.TrimSpace(first)
}

func isLoopbackHealthProbe(r *http.Request) bool {
	if r.URL.Path != "/health" {
		return false
	}
	peer := security.ExtractRemoteIP(r.RemoteAddr)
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
func RequestHostAllowed(r *http.Request, cfg *config.Config, networks []netip.Prefix) (bool, string) {
	if hasInvalidPublicOrigin(cfg) {
		return false, "PUBLIC_ORIGIN is invalid"
	}
	if isLoopbackHealthProbe(r) {
		return true, ""
	}
	host := NormalizeHost(requestRawHost(r))
	if host == "" || !hostAllowed(host, cfg) {
		return false, "Host is not allowed"
	}
	if isTrustedProxyRequest(r, cfg, networks) {
		if fwdHost := firstForwardedHost(r); fwdHost != "" {
			normFwd := NormalizeHost(fwdHost)
			if normFwd == "" || !hostAllowed(normFwd, cfg) {
				return false, "Forwarded host is not allowed"
			}
		}
	}
	return true, ""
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
func GetRequestOrigin(r *http.Request, cfg *config.Config, networks []netip.Prefix) string {
	if pub := configuredPublicOrigin(cfg); pub != "" {
		return pub
	}
	scheme := requestScheme(r)
	host := NormalizeHost(requestRawHost(r))
	if host == "" {
		return ""
	}
	if isTrustedProxyRequest(r, cfg, networks) {
		if fwdProto := r.Header.Get("X-Forwarded-Proto"); fwdProto != "" {
			first, _, _ := strings.Cut(fwdProto, ",")
			trustedScheme := strings.ToLower(strings.TrimSpace(first))
			if trustedScheme == "http" || trustedScheme == "https" {
				scheme = trustedScheme
			}
		}
		if fwdHost := firstForwardedHost(r); fwdHost != "" {
			normFwd := NormalizeHost(fwdHost)
			if normFwd == "" {
				return ""
			}
			host = normFwd
		}
	}
	return NormalizeOrigin(scheme + "://" + host)
}

// RequestIsHTTPS returns true if the client reached the service over HTTPS.
func RequestIsHTTPS(r *http.Request, cfg *config.Config, networks []netip.Prefix) bool {
	origin := GetRequestOrigin(r, cfg, networks)
	return strings.HasPrefix(origin, "https://")
}

// CSRFOriginAllowed enforces CSRF validation on unsafe HTTP methods.
func CSRFOriginAllowed(r *http.Request, cfg *config.Config, networks []netip.Prefix) bool {
	if !cfg.CSRFOriginCheckEnabled || isCSRFSafeMethod(r.Method) {
		return true
	}
	if ok, _ := RequestHostAllowed(r, cfg, networks); !ok {
		return false
	}
	expectedOrigin := GetRequestOrigin(r, cfg, networks)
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
