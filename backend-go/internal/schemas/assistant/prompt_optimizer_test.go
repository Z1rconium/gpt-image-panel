package assistant

import (
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

func TestPromptOptimizeRequestValidation(t *testing.T) {
	t.Parallel()
	req, err := DecodePromptOptimizeRequest([]byte(`{"prompt":"  a sunny meadow  ","intent":"  add mist ","target_language":"zh-CN","quality":"high"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Prompt != "a sunny meadow" || req.Intent == nil || *req.Intent != "add mist" || req.TargetLanguage != "zh-CN" {
		t.Fatalf("unexpected decoded req: %+v", req)
	}

	if _, err := DecodePromptOptimizeRequest([]byte(`{"prompt":"   "}`)); err == nil {
		t.Fatal("expected whitespace-only prompt rejection")
	} else if _, ok := err.(*validate.ValidationErrors); !ok {
		t.Fatalf("expected ValidationErrors, got %T", err)
	}
	if _, err := DecodePromptOptimizeRequest([]byte(`{"prompt":"ok","extra":1}`)); err == nil {
		t.Fatal("expected extra field rejection")
	}
	if _, err := DecodePromptOptimizerSystemPromptRequest([]byte(`{"system_prompt":"   "}`)); err == nil {
		t.Fatal("expected blank system_prompt rejection")
	}
	probe, err := DecodeCredentialProbeRequest(nil)
	if err != nil || probe != nil {
		t.Fatalf("expected nil probe on empty body, got (%+v, %v)", probe, err)
	}
}
