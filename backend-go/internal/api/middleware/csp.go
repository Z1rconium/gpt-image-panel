package middleware

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
)

const turnstileOrigin = "https://challenges.cloudflare.com"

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

// AddScriptNonceBytes injects nonce="<nonce>" into <script> tags lacking a
// nonce attribute, in one byte scan (the old implementation ran two regex
// passes per tag on every SPA navigation) and without copying the whole page
// into a string and back.
func AddScriptNonceBytes(html []byte, nonce string) []byte {
	nonceAttr := []byte(` nonce="` + nonce + `"`)
	last := 0
	var out []byte
	for i := 0; i+7 < len(html); i++ {
		if html[i] != '<' || !asciiEqualFold(html[i+1:i+7], "script") {
			continue
		}
		j := i + 7
		for j < len(html) && html[j] != '>' {
			j++
		}
		if j >= len(html) {
			continue
		}
		attrs := html[i+7 : j]
		if hasNonceAttrFold(attrs) {
			i = j
			continue
		}
		if out == nil {
			out = make([]byte, 0, len(html)+4*len(nonceAttr))
		}
		out = append(out, html[last:i+7]...)
		out = append(out, nonceAttr...)
		out = append(out, attrs...)
		out = append(out, '>')
		last = j + 1
		i = j
	}
	if out == nil {
		return html
	}
	return append(out, html[last:]...)
}

// AddScriptNonce injects nonce="<nonce>" into <script> tags lacking a nonce attribute.
func AddScriptNonce(html, nonce string) string {
	return string(AddScriptNonceBytes([]byte(html), nonce))
}

func asciiEqualFold(b []byte, lower string) bool {
	if len(b) != len(lower) {
		return false
	}
	for i := 0; i < len(lower); i++ {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func isRegexSpaceByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	}
	return false
}

// hasNonceAttrFold reports whether attrs contains a nonce attribute
// (case-insensitive "\snonce\s*=" like the historical regex).
func hasNonceAttrFold(attrs []byte) bool {
	for i := 0; i+6 <= len(attrs); i++ {
		if !isRegexSpaceByte(attrs[i]) {
			continue
		}
		if !asciiEqualFold(attrs[i+1:i+6], "nonce") {
			continue
		}
		k := i + 6
		for k < len(attrs) && isRegexSpaceByte(attrs[k]) {
			k++
		}
		if k < len(attrs) && attrs[k] == '=' {
			return true
		}
	}
	return false
}
