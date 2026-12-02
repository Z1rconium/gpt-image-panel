package upstream

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

func TestBuildPayloadsAndPromptGuard(t *testing.T) {
	req, err := generation.DecodeGenerateRequest([]byte(`{
		"prompt": "a red fox",
		"model": "gpt-image-2.6-flare",
		"output_format": "webp",
		"complexity": "high",
		"background": "chroma_green",
		"safety_identifier": "u1"
	}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	params, err := BuildImageParams(req, true)
	if err != nil {
		t.Fatalf("build params: %v", err)
	}
	if params["output_format"] != "png" {
		t.Fatalf("chroma_green should send output_format=png, got %v", params["output_format"])
	}
	if params["background"] != "opaque" {
		t.Fatalf("chroma_green should send background=opaque, got %v", params["background"])
	}
	if params["complexity"] != "high" {
		t.Fatalf("expected complexity=high, got %v", params["complexity"])
	}
	promptStr, _ := params["prompt"].(string)
	if !strings.HasPrefix(promptStr, PromptGuardPrefix+"\n\n") {
		t.Fatalf("expected PromptGuardPrefix first, got %q", promptStr)
	}
	if !strings.Contains(promptStr, "pure bright green (#00FF00)") {
		t.Fatalf("expected chroma green instruction inside guarded prompt, got %q", promptStr)
	}

	// Responses payload streaming vs non-streaming
	respReq := BuildResponsesRequestData(&config.Config{DefaultResponsesModel: "gpt-resp"}, req, false, true, 3)
	if respReq["stream"] != true {
		t.Fatalf("expected stream=true, got %v", respReq["stream"])
	}
	tools, _ := respReq["tools"].([]map[string]any)
	if len(tools) != 1 || tools[0]["partial_images"] != 3 {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	// Chat completions payload
	chatReq := BuildChatCompletionsRequestData(req, false)
	msgs, _ := chatReq["messages"].([]map[string]any)
	if len(msgs) != 1 || msgs[0]["role"] != "user" {
		t.Fatalf("unexpected chat messages: %+v", msgs)
	}
}

func TestSSEAndChatExtraction(t *testing.T) {
	pngB64 := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="
	sseRaw := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Here ![img](https://cdn.example.com/a.png)\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\" and data:image/png;base64," + pngB64 + "\"}}],\"usage\":{\"total_tokens\":42}}\n\n" +
		"data: [DONE]\n\n"

	events, err := ParseSSEEvents(sseRaw)
	if err != nil {
		t.Fatalf("parse sse: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("want 2 events, got %d", len(events))
	}
	usage := ExtractUsageFromSSEEvents(events)
	if usage["total_tokens"] != float64(42) {
		t.Fatalf("want usage total_tokens=42, got %+v", usage)
	}
	imgs := ExtractChatCompletionImageResults(map[string]any{"_sse_events": events})
	if len(imgs) != 2 {
		t.Fatalf("want 2 extracted chat images, got %+v", imgs)
	}

	// Bounded SSE reader limits
	overFrame := "data: {\"x\":\"" + strings.Repeat("a", 200) + "\"}\n\n"
	err = IterBoundedSSEJSONEvents(strings.NewReader(overFrame), 1024, 100, "test", func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "frame exceeded") {
		t.Fatalf("expected frame exceeded error, got %v", err)
	}
	err = IterBoundedSSEJSONEvents(strings.NewReader(overFrame), 50, 1024, "test", func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "exceeded max size") {
		t.Fatalf("expected total size exceeded error, got %v", err)
	}

	_ = base64.StdEncoding
	_ = json.Marshal
}

func TestImageDiagnosticsAndRenderHelpers(t *testing.T) {
	req, err := generation.DecodeGenerateRequest([]byte(`{"prompt":"sunset","size":"1024x1024","quality":"high"}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	actual := [2]int{1024, 1536}
	codes := ImageDiagnostics(req, "/v1/images/generations", true, "prefix sunset", "completely rewritten", "1024x1536", "low", &actual)
	joined := strings.Join(codes, ",")
	for _, want := range []string{"prompt_rewritten_despite_guard", "size_ignored", "quality_ignored"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected diagnostic %q in %v", want, codes)
		}
	}

	path, err := RenderSubmitPath("/models/{{model}}/generate", "flux-dev/v1")
	if err != nil || path != "/models/flux-dev/v1/generate" {
		t.Fatalf("RenderSubmitPath got (%q, %v)", path, err)
	}
	if _, err := RenderSubmitPath("/models/{{model}}/generate", "../evil"); err == nil {
		t.Fatal("expected unsafe model path error")
	}
	tplURL, err := RenderURLTemplate("/tasks/{{task_id}}/status", "task/123")
	if err != nil || tplURL != "/tasks/task%2F123/status" {
		t.Fatalf("RenderURLTemplate got (%q, %v)", tplURL, err)
	}
}
