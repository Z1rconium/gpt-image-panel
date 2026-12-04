package middleware

import (
	"crypto/rand"
	"encoding/base64"
	"regexp"
	"strings"
)

const turnstileOrigin = "https://challenges.cloudflare.com"

var (
	scriptTagRe = regexp.MustCompile(`(?i)<script(?P<attrs>[^>]*)>`)
	nonceAttrRe = regexp.MustCompile(`(?i)\snonce\s*=`)
)

// ContentSecurityPolicy is the default CSP without a script nonce.
var ContentSecurityPolicy = BuildContentSecurityPolicy("")

// BuildContentSecurityPolicy builds the CSP header value matching backend/app/api/csp.py.
func BuildContentSecurityPolicy(scriptNonce string) string {
	scriptSources := []string{"'self'"}
	scriptElemSources := []string{"'self'"}
	if scriptNonce != "" {
		nonceSource := "'nonce-" + scriptNonce + "'"
		scriptSources = append(scriptSources, nonceSource)
		scriptElemSources = append(scriptElemSources, nonceSource)
	}
	scriptSources = append(scriptSources, turnstileOrigin)
	scriptElemSources = append(scriptElemSources, turnstileOrigin)

	return strings.Join([]string{
		"default-src 'self'",
		"base-uri 'self'",
		"object-src 'none'",
		"frame-ancestors 'none'",
		"form-action 'self'",
		"script-src " + strings.Join(scriptSources, " "),
		"script-src-elem " + strings.Join(scriptElemSources, " "),
		"script-src-attr 'none'",
		"style-src 'self'",
		"style-src-attr 'unsafe-inline'",
		"img-src 'self' data: blob:",
		"font-src 'self' data:",
		"worker-src 'self'",
		"connect-src 'self' " + turnstileOrigin,
		"frame-src " + turnstileOrigin,
	}, "; ")
}

// NewScriptNonce generates a URL-safe random 16-byte nonce matching Python secrets.token_urlsafe(16).
func NewScriptNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// AddScriptNonceBytes is AddScriptNonce over bytes: it avoids copying the whole
// page into a string and back on every SPA navigation.
func AddScriptNonceBytes(html []byte, nonce string) []byte {
	nonceAttr := []byte(` nonce="` + nonce + `"`)
	return scriptTagRe.ReplaceAllFunc(html, func(full []byte) []byte {
		sub := scriptTagRe.FindSubmatch(full)
		if len(sub) < 2 {
			return full
		}
		attrs := sub[1]
		if nonceAttrRe.Match(attrs) {
			return full
		}
		out := make([]byte, 0, len(full)+len(nonceAttr))
		out = append(out, `<script`...)
		out = append(out, nonceAttr...)
		out = append(out, attrs...)
		return append(out, '>')
	})
}

// AddScriptNonce injects nonce="<nonce>" into <script> tags lacking a nonce attribute.
func AddScriptNonce(html, nonce string) string {
	return scriptTagRe.ReplaceAllStringFunc(html, func(full string) string {
		sub := scriptTagRe.FindStringSubmatch(full)
		if len(sub) < 2 {
			return full
		}
		attrs := sub[1]
		if nonceAttrRe.MatchString(attrs) {
			return full
		}
		return `<script nonce="` + nonce + `"` + attrs + `>`
	})
}
