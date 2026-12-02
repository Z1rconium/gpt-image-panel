//go:build testhooks

package agentclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

func TestStreamAgentResponseSSERoundtripAndErrors(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "tools-unsupported":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"function calling tools are not supported"}}`))
		case "eof-truncated":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		case "responses-sse":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.web_search_call.searching\",\"item_id\":\"ws1\"}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"content_index\":0,\"delta\":\"🌲 ok\"}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"fallback json"}}]}`))
		}
	}))
	defer srv.Close()

	t.Setenv("GO_TEST_REWRITE_EXAMPLE_HOSTS", "1")
	t.Setenv("GO_TEST_UPSTREAM_ORIGIN", srv.URL)

	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfgStore := config.NewStore(cfg)
	cli := NewClient(cfgStore, httpx.NewClientPool(cfg))

	mode = "responses-sse"
	var evs []AgentStreamEvent
	err := cli.StreamAgentResponse(context.Background(), StreamParams{
		APIURL:       "https://api.example.com",
		APIKey:       "sk-test",
		APIPath:      apipaths.ResponsesAPIPath,
		Model:        "gpt-4o",
		Instructions: "sys",
		Items:        []AgentItem{UserItem{Text: "hi"}},
		WebSearch:    true,
		MaxToolCalls: 2,
	}, func(ev AgentStreamEvent) error {
		evs = append(evs, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("responses SSE failed: %v", err)
	}
	if fin, ok := evs[len(evs)-1].(Finish); !ok || !fin.Complete || fin.Truncated {
		t.Fatalf("expected complete Finish, got %+v", evs)
	}

	mode = "eof-truncated"
	evs = nil
	err = cli.StreamAgentResponse(context.Background(), StreamParams{
		APIURL:       "https://api.example.com",
		APIKey:       "sk-test",
		APIPath:      apipaths.ChatCompletionsAPIPath,
		Model:        "gpt-4o",
		Instructions: "sys",
		Items:        []AgentItem{UserItem{Text: "hi"}},
	}, func(ev AgentStreamEvent) error {
		evs = append(evs, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("eof stream unexpected error: %v", err)
	}
	if fin, ok := evs[len(evs)-1].(Finish); !ok || fin.Complete || !fin.Truncated {
		t.Fatalf("expected incomplete EOF Finish, got %+v", evs)
	}

	mode = "tools-unsupported"
	err = cli.StreamAgentResponse(context.Background(), StreamParams{
		APIURL:  "https://api.example.com",
		APIKey:  "sk-test",
		APIPath: apipaths.ChatCompletionsAPIPath,
		Model:   "gpt-4o",
		Tools:   []ToolSpec{{Name: "fn", Description: "d", Parameters: map[string]any{"type": "object"}}},
	}, func(AgentStreamEvent) error { return nil })
	var tuErr *ToolsUnsupportedError
	if !errors.As(err, &tuErr) {
		t.Fatalf("expected ToolsUnsupportedError, got %v", err)
	}
}
