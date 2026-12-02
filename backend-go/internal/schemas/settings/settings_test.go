package settings

import (
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func TestSettingsAndOverallConfigSchemas(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })

	if _, err := DecodeSettingsRequest([]byte(`{}`), cfg); err == nil || !strings.Contains(err.Error(), "api_url - Field required") {
		t.Fatalf("expected api_url required error, got %v", err)
	}
	if _, err := DecodeSettingsRequest([]byte(`{"api_url":"http://example.com"}`), cfg); err == nil || !strings.Contains(err.Error(), "API URL must use https://") {
		t.Fatalf("expected https error, got %v", err)
	}
	if _, err := DecodeR2BackupSettingsRequest([]byte(`{"sync_interval_hours":"5"}`), cfg); err == nil || !strings.Contains(err.Error(), "sync_interval_hours - Input should be a valid integer") {
		t.Fatalf("expected strict int rejection, got %v", err)
	}
	if _, err := DecodePresetOrderRequest([]byte(`{"preset_ids":[]}`)); err == nil || !strings.Contains(err.Error(), "List should have at least 1 item") {
		t.Fatalf("expected empty list rejection, got %v", err)
	}
	if _, err := DecodeOverallConfigUpdateRequest([]byte(`{"updates":[{"name":"K","value":"v","clear_override":true}]}`)); err == nil || !strings.Contains(err.Error(), "clear_override cannot be combined with value") {
		t.Fatalf("expected clear_override conflict error, got %v", err)
	}
	if _, err := DecodeSettingsRequest([]byte(`{"api_url":"https://api.example.com","ai_assistant":{"api_key":"********"}}`), cfg); err != nil {
		t.Fatalf("expected masked api_key passthrough in ai_assistant, got %v", err)
	}
	if _, err := DecodeSettingsRequest([]byte(`{"api_url":"https://api.example.com","api_key":"********"}`), cfg); err == nil {
		t.Fatal("expected masked api_key rejected on SettingsRequest.api_key when ALLOW_PLAINTEXT_SECRETS=false")
	}
}
