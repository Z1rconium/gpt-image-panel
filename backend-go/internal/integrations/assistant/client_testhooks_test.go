//go:build testhooks

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

func TestRequestAssistantJSONRoundtripAndErrors(t *testing.T) {
	var caseMode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch caseMode {
		case "truncated":
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"{\"a\":"}}]}`))
		case "oversize":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + strings.Repeat("x", 2*1024*1024) + `"}}]}`))
		case "not-json-obj":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"[1,2,3]"}}]}`))
		case "auth-fail":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid key sk-test-secret"}}`))
		case "slow":
			time.Sleep(1500 * time.Millisecond)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
		default:
			if r.URL.Path == "/v1/responses" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model":       "gpt-4o-resp",
					"status":      "completed",
					"output_text": `{"prompt":"sunlit studio"}`,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "gpt-4o-chat",
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message":       map[string]any{"content": "```json\n{\"prompt\":\"neon alley\"}\n```"},
				}},
			})
		}
	}))
	defer srv.Close()

	t.Setenv("GO_TEST_REWRITE_EXAMPLE_HOSTS", "1")
	t.Setenv("GO_TEST_UPSTREAM_ORIGIN", srv.URL)

	cfgStore := testConfigStore(1)
	cli := NewClient(cfgStore, httpx.NewClientPool(cfgStore.Load()))

	res, model, _, err := cli.RequestAssistantJSON(context.Background(), RequestParams{
		APIURL:  "https://api.example.com",
		APIKey:  "sk-test-secret",
		APIPath: apipaths.ChatCompletionsAPIPath,
		Model:   "gpt-4o",
	})
	if err != nil || res["prompt"] != "neon alley" || model != "gpt-4o-chat" {
		t.Fatalf("unexpected chat result: res=%v model=%q err=%v", res, model, err)
	}

	res2, model2, _, err := cli.RequestAssistantJSON(context.Background(), RequestParams{
		APIURL:  "https://api.example.com",
		APIKey:  "sk-test-secret",
		APIPath: apipaths.ResponsesAPIPath,
		Model:   "gpt-4o",
	})
	if err != nil || res2["prompt"] != "sunlit studio" || model2 != "gpt-4o-resp" {
		t.Fatalf("unexpected responses result: res=%v model=%q err=%v", res2, model2, err)
	}

	for _, tc := range []string{"truncated", "oversize", "not-json-obj"} {
		caseMode = tc
		_, _, _, err := cli.RequestAssistantJSON(context.Background(), RequestParams{
			APIURL:  "https://api.example.com",
			APIKey:  "sk-test-secret",
			APIPath: apipaths.ChatCompletionsAPIPath,
			Model:   "gpt-4o",
		})
		var upErr *Error
		if !errors.As(err, &upErr) || upErr.Status != http.StatusBadGateway {
			t.Fatalf("%s: expected 502 Error, got %v", tc, err)
		}
	}

	caseMode = "auth-fail"
	probe := cli.ProbeEndpoint(context.Background(), "https://api.example.com", "sk-test-secret", apipaths.ChatCompletionsAPIPath, "gpt-4o", 2)
	if probe.Status != "error" || probe.StatusCode != http.StatusUnauthorized || strings.Contains(probe.Message, "sk-test-secret") {
		t.Fatalf("unexpected 401 probe result: %+v", probe)
	}

	caseMode = "slow"
	_, _, _, err = cli.RequestAssistantJSON(context.Background(), RequestParams{
		APIURL:         "https://api.example.com",
		APIKey:         "sk-test-secret",
		APIPath:        apipaths.ChatCompletionsAPIPath,
		Model:          "gpt-4o",
		TimeoutSeconds: 1,
	})
	var toErr *TimeoutError
	if !errors.As(err, &toErr) {
		t.Fatalf("expected TimeoutError, got %v", err)
	}
}
