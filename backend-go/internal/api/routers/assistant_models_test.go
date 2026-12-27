package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

type modelsRouteFixture struct {
	mux     *http.ServeMux
	store   *settingsstore.Store
	hits    *atomic.Int32
	lastURL *atomic.Value
}

func newModelsRouteFixture(t *testing.T, upstreamURL string) modelsRouteFixture {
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
	metrics := observability.NewMetricsStore(64)
	database, err := db.Open(cfgStore, metrics, nil)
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

	pool := httpx.NewClientPool(cfg, httpx.WithTestOrigins(upstreamURL, upstreamURL))
	t.Cleanup(pool.Close)
	coord := coordination.NewStore(database)
	st := settingsstore.NewStore(database, cfgStore)
	gal := gallerystore.NewStore(database)
	ij := ijstore.NewStore(database, metrics)
	gj := galleryjobs.NewService(cfgStore, coord, gal, st, metrics, nil)
	vp := visionpreviews.NewService(cfgStore, metrics)
	svc := assistantsvc.NewService(cfgStore, coord, st, gal, ij, gj, vp, metrics, assistantsvc.WithHTTPPool(pool))
	t.Cleanup(func() { svc.Drain() })

	h := NewAssistantHandler(cfgStore, svc)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/assistant/models", h.Models)
	return modelsRouteFixture{mux: mux, store: st}
}

func TestAssistantModelsRouteContract(t *testing.T) {
	var (
		hits    atomic.Int32
		lastURL atomic.Value
		mode    atomic.Value
	)
	mode.Store("ok")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		lastURL.Store(r.URL.Path + "|" + r.Header.Get("Authorization"))
		if mode.Load() == "unauthorized" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"org/model-a"},{"id":"model-b"}]}`))
	}))
	defer upstream.Close()

	fixture := newModelsRouteFixture(t, upstream.URL)
	ctx := context.Background()
	if err := fixture.store.SavePromptOptimizerSettings(ctx, settingsstore.PromptOptimizerSettings{
		Enabled:        true,
		APIURL:         "https://api.example.com/relay/v1/chat/completions",
		APIKey:         "sk-opt-secret",
		Model:          "",
		TimeoutSeconds: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{Enabled: true}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	fixture.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/models", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var body struct {
		Models []string `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(body.Models) != 2 || body.Models[0] != "model-b" || body.Models[1] != "org/model-a" {
		t.Fatalf("models = %v", body.Models)
	}
	if got, _ := lastURL.Load().(string); got != "/relay/v1/models|Bearer sk-opt-secret" {
		t.Fatalf("upstream request = %q", got)
	}

	// Unknown fields and wrong types are validation errors, and never reach upstream.
	for _, payload := range []string{`{"unknown":1}`, `{"api_url":123}`, `{"api_key":{"a":1}}`} {
		before := hits.Load()
		rec = httptest.NewRecorder()
		fixture.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/models", bytes.NewBufferString(payload)))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("payload %s: status = %d body=%s", payload, rec.Code, rec.Body.String())
		}
		var errBody struct {
			ErrorCode string `json:"error_code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
		if errBody.ErrorCode != "validation_error" {
			t.Fatalf("payload %s: error_code = %q", payload, errBody.ErrorCode)
		}
		if hits.Load() != before {
			t.Fatalf("payload %s reached upstream despite a validation error", payload)
		}
	}

	// An upstream 401 is reported as a distinct 502 classification, never as a
	// panel session failure.
	mode.Store("unauthorized")
	rec = httptest.NewRecorder()
	fixture.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/models", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("upstream 401 surfaced as %d body=%s", rec.Code, rec.Body.String())
	}
	var errBody struct {
		ErrorCode string `json:"error_code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.ErrorCode != "assistant_models_unauthorized" {
		t.Fatalf("error_code = %q, want assistant_models_unauthorized", errBody.ErrorCode)
	}
}

func TestAssistantModelsRouteDisabledAssistant(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()

	fixture := newModelsRouteFixture(t, upstream.URL)
	ctx := context.Background()
	if err := fixture.store.SavePromptOptimizerSettings(ctx, settingsstore.PromptOptimizerSettings{
		Enabled: true,
		APIURL:  "https://api.example.com/v1/chat/completions",
		APIKey:  "sk-opt-secret",
	}); err != nil {
		t.Fatal(err)
	}
	// An explicitly disabled assistant must not query the saved connection.
	if err := fixture.store.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{Enabled: false}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	fixture.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/models", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var errBody struct {
		ErrorCode string `json:"error_code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
	if errBody.ErrorCode != "assistant_models_disabled" {
		t.Fatalf("error_code = %q, want assistant_models_disabled", errBody.ErrorCode)
	}
}
