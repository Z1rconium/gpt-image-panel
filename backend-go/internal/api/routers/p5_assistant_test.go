package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func newTestAssistantRouter(t *testing.T) (*AssistantHandler, *http.ServeMux, *config.Store) {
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

	coord := coordination.NewStore(database)
	st := settingsstore.NewStore(database, cfgStore)
	gal := gallerystore.NewStore(database)
	ij := ijstore.NewStore(database, metrics)
	gj := galleryjobs.NewService(cfgStore, coord, gal, st, metrics, nil)
	vp := visionpreviews.NewService(cfgStore, metrics)
	svc := assistantsvc.NewService(cfgStore, coord, st, gal, ij, gj, vp, metrics)
	gj.SetAIAnalyzeRunner(svc.RunAIAnalyzeJob)
	t.Cleanup(func() { svc.Drain() })

	h := NewAssistantHandler(cfgStore, svc)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/assistant/health", h.Health)
	mux.HandleFunc("POST /api/assistant/prompt/rewrite", h.RewritePrompt)
	mux.HandleFunc("POST /api/assistant/prompt/check", h.CheckPrompt)
	mux.HandleFunc("POST /api/assistant/prompt/variants", h.PromptVariants)
	mux.HandleFunc("POST /api/assistant/generate/recommend-params", h.RecommendParams)
	mux.HandleFunc("POST /api/assistant/jobs/{job_id}/diagnose", h.DiagnoseJob)
	mux.HandleFunc("POST /api/assistant/edit/plan", h.PlanEdit)
	mux.HandleFunc("POST /api/assistant/image/prompt", h.UploadedImagePrompt)
	mux.HandleFunc("POST /api/assistant/image/prompt/optimize", h.OptimizeUploadedImagePrompt)
	mux.HandleFunc("GET /api/assistant/gallery/{image_id}/metadata", h.GetGalleryMetadata)
	mux.HandleFunc("POST /api/assistant/gallery/{image_id}/describe", h.DescribeGalleryImage)
	mux.HandleFunc("POST /api/assistant/gallery/{image_id}/prompt", h.PromptGalleryImage)
	mux.HandleFunc("POST /api/assistant/gallery/{image_id}/analyze", h.AnalyzeGalleryImage)
	mux.HandleFunc("POST /api/assistant/gallery/batch/analyze", h.BatchAnalyzeGallery)
	mux.HandleFunc("GET /api/assistant/gallery/batch/analyze/{job_id}", h.GetBatchAnalyzeJob)
	mux.HandleFunc("GET /api/assistant/gallery/batch/analyze/{job_id}/events", h.StreamBatchAnalyzeJob)
	return h, mux, cfgStore
}

func TestAssistantRoutesValidationAndHealth(t *testing.T) {
	_, mux, _ := newTestAssistantRouter(t)

	// 1. Health returns 200 JSON even when disabled/unconfigured, and rejects unknown draft keys with 422.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/assistant/health=%d body=%s", rec.Code, rec.Body.String())
	}
	var healthBody map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &healthBody)
	if healthBody["status"] != "error" {
		t.Fatalf("expected status=error, got %v", healthBody)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/health", bytes.NewBufferString(`{"unknown_field":1}`)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for unknown draft field, got %d", rec.Code)
	}

	// 2. Reject unknown field on rewrite -> 422
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/prompt/rewrite", bytes.NewBufferString(`{"prompt":"hi","extra":1}`)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on extra rewrite field, got %d", rec.Code)
	}

	// 3. SVG upload rejected with 400 on /api/assistant/image/prompt
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", `form-data; name="image"; filename="vector.svg"`)
	hdr.Set("Content-Type", "image/svg+xml")
	pw, _ := mw.CreatePart(hdr)
	_, _ = pw.Write([]byte(`<svg></svg>`))
	_ = mw.WriteField("target_language", "en")
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/assistant/image/prompt", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for svg upload, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Static batch/analyze route does not collide with {image_id}/analyze
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/assistant/gallery/batch/analyze", bytes.NewBufferString(`{"ids":[]}`)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for empty batch ids, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Missing batch analyze job returns 404
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/assistant/gallery/batch/analyze/missing-job", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing batch analyze job, got %d", rec.Code)
	}
}
