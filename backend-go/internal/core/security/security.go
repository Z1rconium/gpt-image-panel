package security

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
)

type accessTokenPayload struct {
	Exp   int64  `json:"exp"`
	Scope string `json:"scope"`
}

// CreateAccessToken mints a Python-compatible HMAC-SHA256 access token.
func CreateAccessToken(accessKey string, sessionMinutes int, now time.Time) (string, time.Time, error) {
	if accessKey == "" {
		return "", time.Time{}, errors.New("No signing secret available. Set ACCESS_KEY.")
	}
	expiresAt := now.UTC().Add(time.Duration(sessionMinutes) * time.Minute)
	payload := accessTokenPayload{
		Exp:   expiresAt.Unix(),
		Scope: "access",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", time.Time{}, err
	}
	payloadPart := base64.RawURLEncoding.EncodeToString(raw)

	mac := hmac.New(sha256.New, []byte(accessKey))
	mac.Write([]byte(payloadPart))
	sigPart := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payloadPart + "." + sigPart, expiresAt, nil
}

// VerifyAccessToken validates a token against accessKey and now using constant-time HMAC comparison.
func VerifyAccessToken(accessKey, token string, now time.Time) (time.Time, bool) {
	if accessKey == "" || token == "" {
		return time.Time{}, false
	}
	payloadPart, signaturePart, ok := strings.Cut(token, ".")
	if !ok || payloadPart == "" || signaturePart == "" {
		return time.Time{}, false
	}

	actualSig, err := base64.RawURLEncoding.DecodeString(signaturePart)
	if err != nil {
		return time.Time{}, false
	}

	mac := hmac.New(sha256.New, []byte(accessKey))
	mac.Write([]byte(payloadPart))
	expectedSig := mac.Sum(nil)

	if !hmac.Equal(actualSig, expectedSig) {
		return time.Time{}, false
	}

	payloadRaw, err := base64.RawURLEncoding.DecodeString(payloadPart)
	if err != nil {
		return time.Time{}, false
	}
	var payload accessTokenPayload
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		return time.Time{}, false
	}
	if payload.Scope != "access" {
		return time.Time{}, false
	}
	expiresAt := time.Unix(payload.Exp, 0).UTC()
	if !expiresAt.After(now.UTC()) {
		return time.Time{}, false
	}
	return expiresAt, true
}

// ParseTrustedProxyNetworks parses comma/semicolon-separated IPs and CIDRs.
func ParseTrustedProxyNetworks(raw string) []netip.Prefix {
	entries := validators.SplitAllowlist(raw, ",;")
	var prefixes []netip.Prefix
	for _, entry := range entries {
		if strings.Contains(entry, "/") {
			if p, err := netip.ParsePrefix(entry); err == nil {
				prefixes = append(prefixes, p.Masked())
			}
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			addr = addr.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	return prefixes
}

// IsTrustedProxyIP checks whether ipStr falls inside any trusted proxy prefix.
func IsTrustedProxyIP(ipStr string, networks []netip.Prefix) bool {
	if len(networks) == 0 {
		return false
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range networks {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// IsTrustedProxy returns true when proxy headers are enabled and clientHost is a trusted proxy.
func IsTrustedProxy(clientHost string, trustProxyHeaders bool, networks []netip.Prefix) bool {
	return trustProxyHeaders && IsTrustedProxyIP(clientHost, networks)
}

// ResolveClientIP resolves the effective client IP from peer IP and optional forwarded headers.
func ResolveClientIP(directIP, xForwardedFor, xRealIP string, trustProxyHeaders bool, networks []netip.Prefix) string {
	if IsTrustedProxy(directIP, trustProxyHeaders, networks) {
		if xForwardedFor != "" {
			var parts []string
			for _, p := range strings.Split(xForwardedFor, ",") {
				if trimmed := strings.TrimSpace(p); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
			for i := len(parts) - 1; i >= 0; i-- {
				if !IsTrustedProxyIP(parts[i], networks) {
					return parts[i]
				}
			}
			if len(parts) > 0 {
				return parts[0]
			}
		}
		if trimmed := strings.TrimSpace(xRealIP); trimmed != "" {
			return trimmed
		}
	}
	return directIP
}

// IPAllowlistRule is one parsed IP_ALLOWLIST entry: either a prefix or a
// single (unmapped) address.
type IPAllowlistRule struct {
	Prefix netip.Prefix
	Addr   netip.Addr
}

// ParseIPAllowlist parses IP_ALLOWLIST once so per-request checks do not
// re-split and re-parse the raw string. A nil result means "no allowlist"
// (everything allowed); a non-nil empty result means entries existed but none
// parsed, which denies everything like the raw-string implementation.
func ParseIPAllowlist(allowlist string) []IPAllowlistRule {
	entries := validators.SplitAllowlist(allowlist, ",;")
	if len(entries) == 0 {
		return nil
	}
	rules := make([]IPAllowlistRule, 0, len(entries))
	for _, entry := range entries {
		if strings.Contains(entry, "/") {
			if p, err := netip.ParsePrefix(entry); err == nil {
				rules = append(rules, IPAllowlistRule{Prefix: p})
			}
		} else if addr, err := netip.ParseAddr(entry); err == nil {
			rules = append(rules, IPAllowlistRule{Addr: addr.Unmap()})
		}
	}
	return rules
}

// IPAllowedByRules checks whether ipText is permitted by parsed allowlist
// rules; nil rules (no allowlist) allow every address.
func IPAllowedByRules(ipText string, rules []IPAllowlistRule) bool {
	if rules == nil {
		return true
	}
	clientIP, err := netip.ParseAddr(strings.TrimSpace(ipText))
	if err != nil {
		return false
	}
	clientIP = clientIP.Unmap()
	for _, rule := range rules {
		if rule.Prefix != (netip.Prefix{}) {
			if rule.Prefix.Contains(clientIP) {
				return true
			}
		} else if rule.Addr != (netip.Addr{}) && clientIP == rule.Addr {
			return true
		}
	}
	return false
}

// IsIPAllowed checks whether ipText is permitted by IP_ALLOWLIST.
func IsIPAllowed(ipText, allowlist string) bool {
	return IPAllowedByRules(ipText, ParseIPAllowlist(allowlist))
}

// ExtractRemoteIP extracts the IP string from an http.Request.RemoteAddr.
func ExtractRemoteIP(remoteAddr string) string {
	host := strings.TrimSpace(remoteAddr)
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().WithZone("").String()
	}
	return host
}
