package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func TestPromptOptimizerOptimizeProbeAndPromptFile(t *testing.T) {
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

	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "app.sqlite3")
	cfg, _ := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return dataDir, true
		case "DATABASE_FILE":
			return dbPath, true
		case "ALLOW_PLAINTEXT_SECRETS":
			return "true", true
		default:
			return "", false
		}
	})
	cfgStore := config.NewStore(cfg)
	pool := httpx.NewClientPool(cfg, httpx.WithTestOrigins(srv.URL, srv.URL))
	defer pool.Close()

	svc := NewService(cfgStore, nil, nil, nil, nil, nil, nil, observability.NewMetricsStore(32), WithHTTPPool(pool))

	if svc.HasCustomOptimizerSystemPrompt() || svc.LoadOptimizerSystemPrompt() != DefaultPromptOptimizerSystemPrompt {
		t.Fatal("expected default system prompt initially")
	}
	if _, err := svc.SaveOptimizerSystemPrompt("Custom prompt\r\nline 2  "); err != nil {
		t.Fatalf("SaveOptimizerSystemPrompt: %v", err)
	}
	if !svc.HasCustomOptimizerSystemPrompt() || svc.LoadOptimizerSystemPrompt() != "Custom prompt\nline 2" {
		t.Fatalf("unexpected saved prompt: %q", svc.LoadOptimizerSystemPrompt())
	}

	opt, modelUsed, _, err := svc.optimizeWithParams(context.Background(), optimizerParams{
		APIURL:  "https://api.example.com",
		APIKey:  "sk-opt",
		Model:   "gpt-4o-mini",
		Request: &assistantschema.PromptOptimizeRequest{Prompt: "lake", TargetLanguage: "en"},
	})
	if err != nil {
		t.Fatalf("Optimize failed: %v", err)
	}
	if opt != "A sunlit mountain lake with crisp reflections" || modelUsed != "gpt-4o-mini-2025" {
		t.Fatalf("unexpected optimize result: opt=%q model=%q", opt, modelUsed)
	}

	database, setStore, cleanup := openAssistantOptimizerTestDB(t, cfgStore)
	defer cleanup()
	_ = database
	if err := setStore.SetSettingValue(context.Background(), "ai_assistant_settings", `{"enabled":true}`); err != nil {
		t.Fatalf("SetSettingValue ai_assistant_settings: %v", err)
	}
	if err := setStore.SetSettingValue(context.Background(), "prompt_optimizer_settings", `{"api_url":"https://api.example.com","api_key":"sk-opt","model":"gpt-4o-mini","timeout_seconds":5}`); err != nil {
		t.Fatalf("SetSettingValue prompt_optimizer_settings: %v", err)
	}

	svcWithStore := NewService(cfgStore, nil, setStore, nil, nil, nil, nil, observability.NewMetricsStore(32), WithHTTPPool(pool))
	optResp, oerr := svcWithStore.OptimizePrompt(context.Background(), &assistantschema.PromptOptimizeRequest{Prompt: "lake", TargetLanguage: "en"})
	if oerr != nil {
		t.Fatalf("OptimizePrompt failed: %v", oerr)
	}
	if optResp.OptimizedPrompt != "A sunlit mountain lake with crisp reflections" || optResp.Model != "gpt-4o-mini-2025" {
		t.Fatalf("unexpected OptimizePrompt response: %+v", optResp)
	}

	health := svcWithStore.PromptOptimizerHealth(context.Background(), true)
	if health.Status != "ok" || health.StatusCode == nil || *health.StatusCode != 200 {
		t.Fatalf("unexpected health response: %+v", health)
	}
}

func openAssistantOptimizerTestDB(t *testing.T, cfgStore *config.Store) (*db.DB, *settingsstore.Store, func()) {
	t.Helper()
	metrics := observability.NewMetricsStore(32)
	database, err := db.Open(cfgStore, metrics, nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := database.EnsureSchema(context.Background()); err != nil {
		_ = database.Close()
		t.Fatalf("EnsureSchema: %v", err)
	}
	return database, settingsstore.NewStore(database, cfgStore), func() { _ = database.Close() }
}
