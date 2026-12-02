//go:build testhooks

package httpx

import (
	"net/url"
	"os"
	"strings"
)

// TestHooksEnabled reports whether the testhooks build tag is active.
func TestHooksEnabled() bool {
	return true
}

// RewriteTestURL rewrites https://api.example.com, https://cdn.example.com, and
// https://hooks.example.com to local FakeUpstream/webhook origins during contract tests
// when GO_TEST_REWRITE_EXAMPLE_HOSTS is set.
func RewriteTestURL(rawURL string) string {
	if os.Getenv("GO_TEST_REWRITE_EXAMPLE_HOSTS") == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	host := strings.ToLower(u.Hostname())
	var targetEnv string
	switch host {
	case "api.example.com", "cdn.example.com":
		targetEnv = strings.TrimSpace(os.Getenv("GO_TEST_UPSTREAM_ORIGIN"))
	case "hooks.example.com":
		targetEnv = strings.TrimSpace(os.Getenv("GO_TEST_WEBHOOK_ORIGIN"))
	}
	if targetEnv == "" {
		return rawURL
	}
	target, err := url.Parse(targetEnv)
	if err != nil {
		return rawURL
	}
	u.Scheme = target.Scheme
	u.Host = target.Host
	basePath := strings.TrimRight(target.Path, "/")
	if basePath != "" {
		u.Path = basePath + u.Path
	}
	return u.String()
}

// IsTestLoopbackAllowed reports whether addr matches one of the explicit test origins
// when GO_TEST_REWRITE_EXAMPLE_HOSTS is enabled.
func IsTestLoopbackAllowed(addr string) bool {
	if os.Getenv("GO_TEST_REWRITE_EXAMPLE_HOSTS") == "" {
		return false
	}
	for _, envKey := range []string{"GO_TEST_UPSTREAM_ORIGIN", "GO_TEST_WEBHOOK_ORIGIN"} {
		raw := strings.TrimSpace(os.Getenv(envKey))
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		if u.Host == addr {
			return true
		}
	}
	return false
}

// PrepareOutgoingURL validates rawURL via validateFn unless rewritten to an allowed test loopback origin.
func PrepareOutgoingURL(rawURL string, validateFn func(string) error) (string, error) {
	rewritten := RewriteTestURL(rawURL)
	if u, err := url.Parse(rewritten); err == nil && IsTestLoopbackAllowed(u.Host) {
		return rewritten, nil
	}
	if validateFn != nil {
		if err := validateFn(rawURL); err != nil {
			return "", err
		}
	}
	return rawURL, nil
}
