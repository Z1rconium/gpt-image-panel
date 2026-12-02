//go:build !testhooks

package httpx

// RewriteTestURL is a no-op in production builds.
func RewriteTestURL(rawURL string) string {
	return rawURL
}

// IsTestLoopbackAllowed always returns false in production builds.
func IsTestLoopbackAllowed(_ string) bool {
	return false
}

// TestHooksEnabled reports whether the testhooks build tag is active.
func TestHooksEnabled() bool {
	return false
}

// PrepareOutgoingURL validates rawURL using validateFn in production builds and returns it unchanged.
func PrepareOutgoingURL(rawURL string, validateFn func(string) error) (string, error) {
	if validateFn != nil {
		if err := validateFn(rawURL); err != nil {
			return "", err
		}
	}
	return rawURL, nil
}
