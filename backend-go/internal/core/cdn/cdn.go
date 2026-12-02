package cdn

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// QuotePathSegment mirrors Python urllib.parse.quote(s, safe="") (RFC 3986 unreserved A-Za-z0-9._~-).
func QuotePathSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// SignedMediaURL mirrors backend/app/core/cdn.py signed_media_url.
func SignedMediaURL(baseURL, filename, secret string, ttlSeconds int, now time.Time) (string, error) {
	if len(secret) < 32 {
		return "", errors.New("CDN_SIGNING_SECRET must contain at least 32 bytes")
	}
	trimmed := strings.TrimSpace(baseURL)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return "", errors.New("Public CDN media base URL must use HTTPS")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("Public CDN media base URL must not include credentials, query, or fragment")
	}
	path := strings.TrimRight(parsed.Path, "/") + "/" + QuotePathSegment(filename)
	expires := now.Unix() + int64(ttlSeconds)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(path + "\n" + strconv.FormatInt(expires, 10)))
	sig := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s://%s%s?exp=%d&sig=%s", parsed.Scheme, parsed.Host, path, expires, sig), nil
}
