package diagnostics

import (
	"strings"
	"testing"
)

func TestUnitDiagnosticsRedactsAndBounds(t *testing.T) {
	t.Parallel()

	d := New(2048)
	d.AddSecrets("super-secret-api-key")
	d.SetCode("poll_timeout")
	d.RecordHTTP("submit", "post", "https://api.example.com/submit?api_key=super-secret-api-key", nil, map[string]any{
		"authorization": "Bearer super-secret-api-key",
		"image_b64":     "data:image/png;base64," + strings.Repeat("A", 3000),
		"nested":        strings.Repeat("x", 2500),
	}, "$.task_id", "failed with super-secret-api-key", nil)

	payload := d.Payload()
	if payload["code"] != "poll_timeout" {
		t.Fatalf("unexpected code: %v", payload["code"])
	}
	stages := payload["stages"].([]map[string]any)
	if len(stages) != 1 {
		t.Fatalf("expected 1 stage, got %d", len(stages))
	}
	if strings.Contains(stages[0]["error"].(string), "super-secret-api-key") {
		t.Fatalf("secret leaked in error: %v", stages[0]["error"])
	}
	if encodeBytesLen(payload) > 2048 {
		t.Fatalf("payload exceeded 2048 bytes: %d", encodeBytesLen(payload))
	}
}
