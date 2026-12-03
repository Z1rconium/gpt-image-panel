package llmclient

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
)

// Error represents a non-timeout HTTP, connection, or response-shape failure from an LLM endpoint.
type Error struct {
	Status  int
	RawBody []byte
	Message string
	Err     error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// TimeoutError represents an upstream timeout when talking to an LLM endpoint.
type TimeoutError struct {
	Message string
	Err     error
}

func (e *TimeoutError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *TimeoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ExtractUpstreamErrorMessage extracts and redacts an upstream JSON error message or falls back to status text.
func ExtractUpstreamErrorMessage(raw []byte, statusCode int, label string, secrets ...string) string {
	if strings.TrimSpace(label) == "" {
		label = "LLM upstream"
	}
	var decoded map[string]any
	if json.Unmarshal(raw, &decoded) == nil {
		if errObj, ok := decoded["error"].(map[string]any); ok {
			if msg, ok := errObj["message"].(string); ok && strings.TrimSpace(msg) != "" {
				return fmt.Sprintf("%s returned HTTP %d: %s", label, statusCode, redaction.RedactSensitiveText(strings.TrimSpace(msg), secrets...))
			}
		}
		if msg, ok := decoded["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return fmt.Sprintf("%s returned HTTP %d: %s", label, statusCode, redaction.RedactSensitiveText(strings.TrimSpace(msg), secrets...))
		}
	}
	return fmt.Sprintf("%s returned HTTP %d", label, statusCode)
}
