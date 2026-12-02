//go:build testhooks

package promptoptimizer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
)

func TestPromptOptimizerClientOptimizeProbeAndPromptFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "gpt-4o-mini-2025",
			"choices": []map[string]any{{
				"finish_reason": "stop",
				"message": map[string]any{
					"content": "```text\n\"A sunlit mountain lake with crisp reflections\"\n```",
				},
			}},
		})
	}))
	defer srv.Close()

	t.Setenv("GO_TEST_REWRITE_EXAMPLE_HOSTS", "1")
	t.Setenv("GO_TEST_UPSTREAM_ORIGIN", srv.URL)

	dataDir := t.TempDir()
	cfg, _ := config.Load(func(k string) (string, bool) {
		if k == "DATA_DIR" {
			return dataDir, true
		}
		return "", false
	})
	cfgStore := config.NewStore(cfg)
	client := NewClient(cfgStore, nil)

	if client.HasCustomSystemPrompt() || client.LoadSystemPrompt() != DefaultSystemPrompt {
		t.Fatal("expected default system prompt initially")
	}
	if _, err := client.SaveSystemPrompt("Custom prompt\r\nline 2  "); err != nil {
		t.Fatalf("SaveSystemPrompt: %v", err)
	}
	if !client.HasCustomSystemPrompt() || client.LoadSystemPrompt() != "Custom prompt\nline 2" {
		t.Fatalf("unexpected saved prompt: %q", client.LoadSystemPrompt())
	}

	opt, modelUsed, _, err := client.Optimize(context.Background(), OptimizeParams{
		APIURL:  "https://api.example.com",
		APIKey:  "sk-opt",
		Model:   "gpt-4o-mini",
		Request: &assistant.PromptOptimizeRequest{Prompt: "lake", TargetLanguage: "en"},
	})
	if err != nil {
		t.Fatalf("Optimize failed: %v", err)
	}
	if opt != "A sunlit mountain lake with crisp reflections" || modelUsed != "gpt-4o-mini-2025" {
		t.Fatalf("unexpected optimize result: opt=%q model=%q", opt, modelUsed)
	}

	health := client.Probe(context.Background(), "https://api.example.com", "sk-opt", "gpt-4o-mini", 5)
	if health.Status != "ok" || health.StatusCode == nil || *health.StatusCode != 200 {
		t.Fatalf("unexpected probe response: %+v", health)
	}
}
