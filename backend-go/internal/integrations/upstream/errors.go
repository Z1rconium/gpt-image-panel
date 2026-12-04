package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
)

const MaxPersistableUpstreamErrorChars = 2000

// UpstreamAPIError marks a semantic or transport failure from an upstream provider.
type UpstreamAPIError struct {
	Message string
	Err     error
}

func (e *UpstreamAPIError) Error() string { return e.Message }
func (e *UpstreamAPIError) Unwrap() error { return e.Err }

// UpstreamImageDownloadError marks an image download/decode limit or fetch failure.
type UpstreamImageDownloadError struct {
	Message string
	Err     error
}

func (e *UpstreamImageDownloadError) Error() string { return e.Message }
func (e *UpstreamImageDownloadError) Unwrap() error { return e.Err }

// AsUpstreamError unwraps e to UpstreamAPIError or UpstreamImageDownloadError.
func AsUpstreamError(err error) bool {
	var apiErr *UpstreamAPIError
	var dlErr *UpstreamImageDownloadError
	return errors.As(err, &apiErr) || errors.As(err, &dlErr)
}

// SanitizeUpstreamErrorText redacts secrets and bounds length for SQLite persistence.
func SanitizeUpstreamErrorText(raw string, secrets ...string) string {
	clean := redaction.RedactSensitiveText(raw, secrets...)
	r := []rune(clean)
	if len(r) > MaxPersistableUpstreamErrorChars {
		return string(r[:MaxPersistableUpstreamErrorChars])
	}
	return clean
}

// GetUpstreamErrorMessage extracts a concise redacted error message from an upstream response body.
func GetUpstreamErrorMessage(status int, responseText string, isJSONResponse bool, secrets ...string) string {
	if isJSONResponse {
		var body map[string]any
		if err := json.Unmarshal([]byte(responseText), &body); err == nil && body != nil {
			if errObj, ok := body["error"].(map[string]any); ok {
				if msg, ok := errObj["message"].(string); ok && msg != "" {
					return SanitizeUpstreamErrorText(msg, secrets...)
				}
				return SanitizeUpstreamErrorText(responseText, secrets...)
			}
			return SanitizeUpstreamErrorText(responseText, secrets...)
		}
		return SanitizeUpstreamErrorText(responseText, secrets...)
	}
	preview := responseText
	if len(preview) > 200 {
		preview = preview[:200]
	}
	return fmt.Sprintf("HTTP %d: %s", status, SanitizeUpstreamErrorText(preview, secrets...))
}

// RaiseUpstreamError converts a >=400 HTTP response into an UpstreamAPIError.
func RaiseUpstreamError(status int, responseText string, isJSONResponse bool, apiPath string, secrets ...string) error {
	errorMsg := GetUpstreamErrorMessage(status, responseText, isJSONResponse, secrets...)
	lower := strings.ToLower(errorMsg)
	unsupportedMarkers := []string{
		"not support", "not_supported", "unsupported",
		"not found", "unknown endpoint", "no route",
	}
	if apiPath == "/v1/images/edits" {
		if status == 404 || status == 405 || status == 501 {
			return &UpstreamAPIError{Message: fmt.Sprintf("Upstream API does not support /v1/images/edits (%d): %s", status, errorMsg)}
		}
		for _, m := range unsupportedMarkers {
			if strings.Contains(lower, m) {
				return &UpstreamAPIError{Message: fmt.Sprintf("Upstream API does not support /v1/images/edits (%d): %s", status, errorMsg)}
			}
		}
	}
	return &UpstreamAPIError{Message: fmt.Sprintf("Upstream API error (%d): %s", status, errorMsg)}
}
