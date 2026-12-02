package assistant

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

func testConfigStore(maxRespMB int) *config.Store {
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.AIAssistantMaxResponseMB = maxRespMB
	return config.NewStore(cfg)
}

func TestAssistantPayloadBuildersAndExtractors(t *testing.T) {
	chatPayload := buildPayload(RequestParams{
		Model:        "gpt-4o",
		SystemPrompt: "Be concise",
		UserPrompt:   "Analyze",
		Schema:       map[string]any{"prompt": "string"},
		Images: []ImageInput{
			{DataURL: "data:image/png;base64,AAA", Label: "Target"},
			{DataURL: "data:image/png;base64,BBB", Label: "Trial"},
		},
		MaxTokens: 500,
	}, apipaths.ChatCompletionsAPIPath)
	msgs, _ := chatPayload["messages"].([]map[string]any)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	parts, _ := msgs[1]["content"].([]map[string]any)
	if len(parts) != 5 {
		t.Fatalf("expected 5 parts in multi-image chat content, got %d", len(parts))
	}

	respPayload := buildPayload(RequestParams{
		Model:        "gpt-4o",
		SystemPrompt: "Be concise",
		UserPrompt:   "Analyze",
		Images:       []ImageInput{{DataURL: "data:image/png;base64,AAA"}},
		MaxTokens:    500,
	}, apipaths.ResponsesAPIPath)
	if _, ok := respPayload["instructions"].(string); !ok {
		t.Fatalf("expected instructions on responses payload")
	}

	if got := stripMarkdownFences("```json\n{\"ok\":true}\n```"); got != `{"ok":true}` {
		t.Fatalf("unexpected fence strip: %q", got)
	}
	if !isTruncatedResponse(map[string]any{"status": "incomplete"}) {
		t.Fatal("expected incomplete to count as truncated")
	}
	if !isTruncatedResponse(map[string]any{"choices": []any{map[string]any{"finish_reason": "length"}}}) {
		t.Fatal("expected finish_reason=length to count as truncated")
	}
	if got := extractAssistantText(map[string]any{
		"output": []any{
			map[string]any{
				"content": []any{map[string]any{"type": "output_text", "text": `{"ok":true}`}},
			},
		},
	}); got != `{"ok":true}` {
		t.Fatalf("unexpected extracted output text: %q", got)
	}
}

func TestAssistantProbeRejectsPrivateIPSSRF(t *testing.T) {
	cfgStore := testConfigStore(1)
	cli := NewClient(cfgStore, httpx.NewClientPool(cfgStore.Load()))

	probe := cli.ProbeEndpoint(context.Background(), "http://127.0.0.1:9", "sk-secret", apipaths.ChatCompletionsAPIPath, "gpt-4o", 2)
	if probe.Status != "error" || probe.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected private URL SSRF probe error, got %+v", probe)
	}
	if strings.Contains(probe.Message, "sk-secret") {
		t.Fatalf("secret leaked in probe message: %s", probe.Message)
	}
}
