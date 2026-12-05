package redaction

import (
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	urlRe        = regexp.MustCompile(`(?i)\b(?:https?|socks5)://[^\s<>"']+`)
	authRe       = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)(?:bearer\s+)?[^\s,;\}\]]+`)
	bearerRe     = regexp.MustCompile(`(?i)\bbearer\s+[^\s,;\}\]]+`)
	credentialRe = regexp.MustCompile(`(?i)(["']?(?:api[_-]?key|access[_-]?key|secret(?:_access_key)?|token|password|passwd)["']?\s*[:=]\s*["']?)[^"',;\s\}\]]+`)
	envVarRefRe  = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)

	redactionHints = []string{
		"://",
		"authorization",
		"bearer",
		"api_key",
		"apikey",
		"api-key",
		"access_key",
		"accesskey",
		"access-key",
		"secret",
		"secretaccesskey",
		"token",
		"password",
		"passwd",
	}
)

// MaskURL masks credentials, query and fragment in a URL, preserving scheme and host.
func MaskURL(rawURL, token, invalid string, requireScheme, hidePath bool) string {
	value := strings.TrimSpace(rawURL)
	if value == "" {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return invalid
	}
	if parsed.Hostname() == "" || (requireScheme && parsed.Scheme == "") {
		return invalid
	}
	if portStr := parsed.Port(); portStr != "" {
		if _, err := strconv.Atoi(portStr); err != nil {
			return invalid
		}
	}

	hostname := parsed.Hostname()
	host := hostname
	if strings.Contains(hostname, ":") && !strings.HasPrefix(hostname, "[") {
		host = "[" + hostname + "]"
	}
	if portStr := parsed.Port(); portStr != "" {
		host = host + ":" + portStr
	}
	if parsed.User != nil {
		host = token + "@" + host
	}

	path := parsed.Path
	if hidePath && path != "" && path != "/" {
		path = "/" + token
	}
	query := ""
	if parsed.RawQuery != "" || parsed.ForceQuery {
		query = token
	}
	fragment := ""
	if parsed.Fragment != "" {
		fragment = token
	}

	var b strings.Builder
	if parsed.Scheme != "" {
		b.WriteString(parsed.Scheme)
		b.WriteString("://")
	} else if host != "" {
		b.WriteString("//")
	}
	b.WriteString(host)
	b.WriteString(path)
	if query != "" {
		b.WriteByte('?')
		b.WriteString(query)
	}
	if fragment != "" {
		b.WriteByte('#')
		b.WriteString(fragment)
	}
	return b.String()
}

func redactURLMatch(raw string) string {
	trailing := ""
	for len(raw) > 0 {
		last := raw[len(raw)-1]
		if last == '.' || last == ',' || last == ')' {
			trailing = string(last) + trailing
			raw = raw[:len(raw)-1]
		} else {
			break
		}
	}
	return MaskURL(raw, "[REDACTED]", "[REDACTED_URL]", false, false) + trailing
}

func asciiFoldEqualAt(s string, offset int, lowerNeedle string) bool {
	for i := 0; i < len(lowerNeedle); i++ {
		c := s[offset+i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerNeedle[i] {
			return false
		}
	}
	return true
}

func containsASCIIFold(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c == first && asciiFoldEqualAt(s, i, lowerNeedle) {
			return true
		}
	}
	return false
}

// RedactSensitiveText scrubs explicit secret values, URL credentials/queries, auth headers, and credential pairs.
func RedactSensitiveText(value string, secretValues ...string) string {
	text := value
	switch len(secretValues) {
	case 0:
	case 1:
		if s := secretValues[0]; s != "" {
			text = strings.ReplaceAll(text, s, "[REDACTED]")
		}
	default:
		filtered := make([]string, 0, len(secretValues))
		for _, s := range secretValues {
			if s != "" {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) > 1 {
			sort.SliceStable(filtered, func(i, j int) bool {
				return len(filtered[i]) > len(filtered[j])
			})
		}
		for _, s := range filtered {
			text = strings.ReplaceAll(text, s, "[REDACTED]")
		}
	}

	hasHint := false
	for _, hint := range redactionHints {
		if containsASCIIFold(text, hint) {
			hasHint = true
			break
		}
	}
	// Preserve Unicode simple case-folding equivalence for long s (U+017F) and Kelvin sign (U+212A).
	if !hasHint && (strings.Contains(text, "\xc5\xbf") || strings.Contains(text, "\xe2\x84\xaa")) {
		lowered := strings.ToLower(text)
		for _, hint := range redactionHints {
			if strings.Contains(lowered, hint) {
				hasHint = true
				break
			}
		}
	}
	if !hasHint {
		return text
	}

	text = urlRe.ReplaceAllStringFunc(text, redactURLMatch)
	text = authRe.ReplaceAllString(text, "${1}[REDACTED]")
	text = bearerRe.ReplaceAllString(text, "Bearer [REDACTED]")
	text = credentialRe.ReplaceAllString(text, "${1}[REDACTED]")
	return text
}

// RedactURL masks credentials, path, query, and fragment of a URL for display.
func RedactURL(rawURL string) string {
	return MaskURL(rawURL, "***", "***", true, true)
}

// MaskWebhookURL masks sensitive parts of an HTTPS webhook URL while preserving ${ENV_VAR} references.
func MaskWebhookURL(rawURL string) string {
	value := strings.TrimSpace(rawURL)
	if value == "" {
		return ""
	}
	if envVarRefRe.MatchString(value) {
		return value
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "***"
	}
	if strings.ToLower(parsed.Scheme) != "https" || parsed.Hostname() == "" {
		return "***"
	}
	hostname := parsed.Hostname()
	host := hostname
	if strings.Contains(hostname, ":") && !strings.HasPrefix(hostname, "[") {
		host = "[" + hostname + "]"
	}
	if port := parsed.Port(); port != "" {
		host += ":" + port
	}
	if parsed.User != nil {
		host = "***@" + host
	}
	path := parsed.Path
	if path != "" && path != "/" {
		path = "/***"
	}
	out := parsed.Scheme + "://" + host + path
	if parsed.RawQuery != "" {
		out += "?***"
	}
	if parsed.Fragment != "" {
		out += "#***"
	}
	return out
}

// MaskSocks5ProxyURL masks passwords in socks5:// proxy URLs while preserving ${ENV_VAR} references.
func MaskSocks5ProxyURL(rawURL string) string {
	value := strings.TrimSpace(rawURL)
	if value == "" {
		return ""
	}
	if envVarRefRe.MatchString(value) {
		return value
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return value
	}
	port := parsed.Port()
	if strings.ToLower(parsed.Scheme) != "socks5" || parsed.Hostname() == "" || port == "" {
		return value
	}
	hostname := parsed.Hostname()
	host := hostname
	if strings.Contains(hostname, ":") && !strings.HasPrefix(hostname, "[") {
		host = "[" + hostname + "]"
	}
	userInfo := ""
	if parsed.User != nil {
		userInfo = parsed.User.Username()
		if _, hasPass := parsed.User.Password(); hasPass {
			userInfo += ":***"
		}
		userInfo += "@"
	}
	return "socks5://" + userInfo + host + ":" + port
}
