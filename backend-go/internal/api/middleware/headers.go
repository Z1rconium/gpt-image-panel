package middleware

import (
	"net/http"
	"strings"
)

const (
	// PermissionsPolicy matches backend/app/api/security_headers.py PERMISSIONS_POLICY.
	PermissionsPolicy = "accelerometer=(), camera=(), display-capture=(), geolocation=(), gyroscope=(), magnetometer=(), microphone=(), midi=(), payment=(), usb=()"
	// StrictTransportSecurity matches STRICT_TRANSPORT_SECURITY.
	StrictTransportSecurity = "max-age=31536000"
)

// ApplySecurityHeaders applies defensive response headers matching security_headers.py.
func ApplySecurityHeaders(h http.Header, hsts bool) {
	if h.Get("Content-Security-Policy") == "" {
		h.Set("Content-Security-Policy", ContentSecurityPolicy)
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Permissions-Policy", PermissionsPolicy)
	if hsts && h.Get("Strict-Transport-Security") == "" {
		h.Set("Strict-Transport-Security", StrictTransportSecurity)
	}
}

// AddVaryCookie ensures Vary includes Cookie without duplicating it.
func AddVaryCookie(h http.Header) {
	addVaryToken(h, "Cookie")
}

func addVaryToken(h http.Header, token string) {
	existing := h.Values("Vary")
	if len(existing) == 0 {
		h.Set("Vary", token)
		return
	}
	var all []string
	for _, raw := range existing {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if strings.EqualFold(trimmed, token) {
				return
			}
			all = append(all, trimmed)
		}
	}
	all = append(all, token)
	h.Set("Vary", strings.Join(all, ", "))
}
