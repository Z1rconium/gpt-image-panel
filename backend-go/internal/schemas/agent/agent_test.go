package agent

import (
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func TestDecodeAgentTurnAndConversationRequests(t *testing.T) {
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })

	req, errs := DecodeAgentTurnRequest([]byte(`{
		"client_turn_id": "turn_12345",
		"text": "Draw a neon cat",
		"attachments": [{"image_id": "img-1"}, {"kind": "asset", "collection_id": "col-1"}],
		"image_params": {"size": "1024x1024", "quality": "high", "output_format": "webp"}
	}`), cfg)
	if errs != nil {
		t.Fatalf("unexpected validation error: %v", errs)
	}
	if len(req.Attachments) != 2 || req.Attachments[0].Kind != "gallery" || req.Attachments[1].Kind != "asset" {
		t.Fatalf("unexpected attachments: %+v", req.Attachments)
	}
	if req.ImageParams.OutputFormat != "webp" {
		t.Fatalf("unexpected image params: %+v", req.ImageParams)
	}

	// edit without source_turn_id/branch_revision -> 422
	if _, errs := DecodeAgentTurnRequest([]byte(`{
		"client_turn_id": "turn_12345",
		"text": "retry",
		"action": "edit"
	}`), cfg); errs == nil {
		t.Fatal("expected validation error for edit without source_turn_id")
	}

	// svg disallowed in agent image_params -> 422
	if _, errs := DecodeAgentTurnRequest([]byte(`{
		"client_turn_id": "turn_12345",
		"text": "hi",
		"image_params": {"output_format": "svg"}
	}`), cfg); errs == nil {
		t.Fatal("expected validation error for svg output_format")
	}

	// extra field forbidden -> 422
	if _, errs := DecodeAgentConversationCreateRequest([]byte(`{"title":"ok","extra":1}`)); errs == nil {
		t.Fatal("expected validation error for extra field")
	}
}
