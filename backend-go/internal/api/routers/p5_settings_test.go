package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	settingssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func newTestSettingsRouter(t *testing.T) (*SettingsHandler, *http.ServeMux) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		case "ALLOW_UNAUTHENTICATED":
			return "true", true
		case "ALLOW_PLAINTEXT_SECRETS":
			return "true", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := settingsstore.NewStore(database, cfgStore)
	svc := settingssvc.NewService(cfgStore, database, st, settingssvc.WithLookupIPs(func(context.Context, string) ([]string, error) {
		return []string{"93.184.216.34"}, nil
	}))
	h := NewSettingsHandler(cfgStore, svc)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/settings", h.GetSettings)
	mux.HandleFunc("POST /api/settings", h.UpdateSettings)
	mux.HandleFunc("GET /api/settings/overall-config", h.GetOverallConfig)
	mux.HandleFunc("PUT /api/settings/overall-config", h.UpdateOverallConfig)
	mux.HandleFunc("POST /api/settings/presets", h.CreatePreset)
	mux.HandleFunc("POST /api/settings/presets/export", h.ExportPreset)
	mux.HandleFunc("POST /api/settings/presets/import/preview", h.PreviewImportPresets)
	mux.HandleFunc("POST /api/settings/presets/import", h.ImportPresets)
	mux.HandleFunc("PUT /api/settings/presets/order", h.ReorderPresets)
	mux.HandleFunc("DELETE /api/settings/presets/{preset_id}", h.DeletePreset)
	mux.HandleFunc("POST /api/settings/presets/{preset_id}/activate", h.ActivatePreset)
	mux.HandleFunc("POST /api/settings/presets/{preset_id}/health", h.CheckPresetHealth)
	mux.HandleFunc("GET /api/settings/provider-mapping/prompt", h.GetProviderMappingPrompt)
	mux.HandleFunc("POST /api/settings/provider-mapping/validate", h.ValidateProviderMapping)
	mux.HandleFunc("POST /api/settings/r2/health", h.CheckR2Health)
	return h, mux
}

func TestSettingsRouterEndpoints(t *testing.T) {
	t.Parallel()
	_, mux := newTestSettingsRouter(t)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /api/settings -> %d: %s", rec.Code, rec.Body.String())
	}

	body := []byte(`{"api_url":"https://api.example.com","api_key":"sk-test","prompt_optimizer":{"enabled":true,"api_url":"https://opt.example.com/v1/responses","model":"gpt-4o-mini","timeout_seconds":30}}`)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("POST /api/settings -> %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	assist, _ := out["ai_assistant"].(map[string]any)
	if assist["api_path"] != "/v1/responses" || assist["api_url"] != "https://opt.example.com" {
		t.Fatalf("expected derived ai_assistant endpoint from prompt_optimizer, got %+v", assist)
	}
}
