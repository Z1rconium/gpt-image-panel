package routers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/promptoptimizer"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func makeP4RouterPNG(t *testing.T, rgba color.RGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: rgba.R, G: rgba.G, B: rgba.B, A: rgba.A})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeP4MaskPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			a := uint8(255)
			if x < 8 {
				a = 0
			}
			img.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 0, A: a})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func newP4RouterHarness(t *testing.T) (
	*config.Store,
	*db.DB,
	*settingsstore.Store,
	*gallerystore.Store,
	*imagejobs.Service,
	*GenerateHandler,
	*EditsHandler,
	*PromptHandler,
) {
	t.Helper()
	_ = imaging.InitVips()
	cfgStore, database, coord, gal, setStore, _ := newP3RouterHarness(t)
	metrics := observability.NewMetricsStore(128)
	ij := ijstore.NewStore(database, metrics)
	limiter := ssefeed.NewLimiter(cfgStore, coord, metrics)
	imgJobs := imagejobs.NewService(imagejobs.Dependencies{
		CfgStore:   cfgStore,
		DB:         database,
		Store:      ij,
		Gallery:    gal,
		Settings:   setStore,
		Coord:      coord,
		Metrics:    metrics,
		SSELimiter: limiter,
	})
	// Seed valid preset URL & key so Enqueue preflight passes
	_ = database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), `
			INSERT INTO api_presets (id, name, api_url, api_key, api_path, default_model, default_response_format, supports_mask, prompt_guard, provider_kind, position, created_at, updated_at)
			VALUES ('default', 'Default', 'https://api.example.com', 'sk-test', '/v1/images/generations', 'gpt-image-2', 'url', 1, 0, 'openai', 0, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')
			ON CONFLICT(id) DO UPDATE SET api_url = excluded.api_url, api_key = excluded.api_key`)
		return err
	})
	promptCli := promptoptimizer.NewClient(cfgStore, nil)
	return cfgStore, database, setStore, gal, imgJobs, NewGenerateHandler(cfgStore, imgJobs), NewEditsHandler(cfgStore, imgJobs), NewPromptHandler(cfgStore, setStore, promptCli)
}

func TestGenerateEditsAndPromptRouters(t *testing.T) {
	cfgStore, database, setStore, _, jobsSvc, genH, editsH, promptH := newP4RouterHarness(t)
	cfg := cfgStore.Load()
	ctx := context.Background()

	// 1. POST /api/generate validation error (422) vs valid enqueue (202)
	rec := httptest.NewRecorder()
	genH.Generate(rec, httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(`{"prompt":"   "}`)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on whitespace prompt, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	genH.Generate(rec, httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(`{"prompt":"mountain sunrise","n":2}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	var genResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &genResp)
	jobID, _ := genResp["job_id"].(string)
	if jobID == "" || genResp["status"] != "queued" || genResp["operation"] != "generation" {
		t.Fatalf("unexpected generate 202 body: %+v", genResp)
	}

	// 2. GET /api/generate/jobs returns JSON array (not object wrapper)
	rec = httptest.NewRecorder()
	genH.ListJobs(rec, httptest.NewRequest(http.MethodGet, "/api/generate/jobs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ListJobs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var jobsList []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &jobsList); err != nil || len(jobsList) != 1 || jobsList[0]["job_id"] != jobID {
		t.Fatalf("expected JSON array with jobID %q, got %s", jobID, rec.Body.String())
	}

	// 3. GET /api/generate/{job_id} and /diagnostics
	rGet := httptest.NewRequest(http.MethodGet, "/api/generate/"+jobID, nil)
	rGet.SetPathValue("job_id", jobID)
	rec = httptest.NewRecorder()
	genH.GetJob(rec, rGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetJob status=%d", rec.Code)
	}
	rDiag := httptest.NewRequest(http.MethodGet, "/api/generate/"+jobID+"/diagnostics", nil)
	rDiag.SetPathValue("job_id", jobID)
	rec = httptest.NewRecorder()
	genH.GetDiagnostics(rec, rDiag)
	if rec.Code != http.StatusOK {
		t.Fatalf("GetDiagnostics status=%d", rec.Code)
	}

	// 4. DELETE /api/generate/{job_id} cancels queued job, second DELETE -> 409, then DELETE history
	rDel := httptest.NewRequest(http.MethodDelete, "/api/generate/"+jobID, nil)
	rDel.SetPathValue("job_id", jobID)
	rec = httptest.NewRecorder()
	genH.CancelJob(rec, rDel)
	if rec.Code != http.StatusOK {
		t.Fatalf("CancelJob status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	genH.CancelJob(rec, rDel)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on double cancel, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	genH.ClearHistory(rec, httptest.NewRequest(http.MethodDelete, "/api/generate/jobs/history", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Deleted 1 job history entry") {
		t.Fatalf("ClearHistory unexpected response: %d %s", rec.Code, rec.Body.String())
	}

	// 5. POST /api/edits with image + mask -> GET mask & POST mask/restore
	srcBytes := makeP4RouterPNG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	maskBytes := makeP4MaskPNG(t)
	srcSum := sha256.Sum256(srcBytes)
	srcHex := hex.EncodeToString(srcSum[:])

	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("prompt", "add hat")
	hImg := make(textproto.MIMEHeader)
	hImg.Set("Content-Disposition", `form-data; name="image"; filename="src.png"`)
	hImg.Set("Content-Type", "image/png")
	pw, _ := mw.CreatePart(hImg)
	_, _ = pw.Write(srcBytes)
	hMask := make(textproto.MIMEHeader)
	hMask.Set("Content-Disposition", `form-data; name="mask"; filename="mask.png"`)
	hMask.Set("Content-Type", "image/png")
	mwPart, _ := mw.CreatePart(hMask)
	_, _ = mwPart.Write(maskBytes)
	_ = mw.Close()

	reqEdit := httptest.NewRequest(http.MethodPost, "/api/edits", &mpBuf)
	reqEdit.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	editsH.EditImage(rec, reqEdit)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("EditImage status=%d body=%s", rec.Code, rec.Body.String())
	}
	var editResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &editResp)
	editID, _ := editResp["job_id"].(string)

	// GET /mask
	rMask := httptest.NewRequest(http.MethodGet, "/api/generate/"+editID+"/mask", nil)
	rMask.SetPathValue("job_id", editID)
	rec = httptest.NewRecorder()
	genH.GetMask(rec, rMask)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("X-Mask-Coverage") == "" {
		t.Fatalf("GetMask failed: code=%d headers=%+v", rec.Code, rec.Header())
	}

	// POST /mask/restore valid sha vs wrong sha
	var resBuf bytes.Buffer
	rmw := multipart.NewWriter(&resBuf)
	_ = rmw.WriteField("source_sha256", srcHex)
	_ = rmw.Close()
	rRestore := httptest.NewRequest(http.MethodPost, "/api/generate/"+editID+"/mask/restore", &resBuf)
	rRestore.Header.Set("Content-Type", rmw.FormDataContentType())
	rRestore.SetPathValue("job_id", editID)
	rec = httptest.NewRecorder()
	genH.RestoreMask(rec, rRestore)
	if rec.Code != http.StatusOK {
		t.Fatalf("RestoreMask valid sha status=%d body=%s", rec.Code, rec.Body.String())
	}

	var badBuf bytes.Buffer
	bmw := multipart.NewWriter(&badBuf)
	_ = bmw.WriteField("source_sha256", strings.Repeat("0", 64))
	_ = bmw.Close()
	rBad := httptest.NewRequest(http.MethodPost, "/api/generate/"+editID+"/mask/restore", &badBuf)
	rBad.Header.Set("Content-Type", bmw.FormDataContentType())
	rBad.SetPathValue("job_id", editID)
	rec = httptest.NewRecorder()
	genH.RestoreMask(rec, rBad)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on wrong sha restore, got %d", rec.Code)
	}

	// 6. POST /api/edits/from-gallery/{image_id}
	seedRouterImage(t, database, cfg, "gal-1", "base", "base.png")
	_ = os.WriteFile(filepath.Join(cfg.ImagesDir, "base.png"), srcBytes, 0o644)
	var gBuf bytes.Buffer
	gmw := multipart.NewWriter(&gBuf)
	_ = gmw.WriteField("prompt", "relight")
	_ = gmw.Close()
	rFromGal := httptest.NewRequest(http.MethodPost, "/api/edits/from-gallery/gal-1", &gBuf)
	rFromGal.Header.Set("Content-Type", gmw.FormDataContentType())
	rFromGal.SetPathValue("image_id", "gal-1")
	rec = httptest.NewRecorder()
	editsH.EditFromGallery(rec, rFromGal)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("EditFromGallery status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 7. SSE stream returns initial snapshot frame & closes cleanly when terminal
	_ = jobsSvc.CancelJob(ctx, editID)
	sseCtx, cancelSSE := context.WithTimeout(ctx, 2*time.Second)
	defer cancelSSE()
	rSSE := httptest.NewRequest(http.MethodGet, "/api/generate/"+editID+"/events", nil).WithContext(sseCtx)
	rSSE.SetPathValue("job_id", editID)
	rec = httptest.NewRecorder()
	genH.StreamJob(rec, rSSE)
	bodyBytes, _ := io.ReadAll(rec.Result().Body)
	if !strings.Contains(string(bodyBytes), "event: job\ndata:") || !strings.Contains(string(bodyBytes), `"cancelled"`) {
		t.Fatalf("unexpected SSE body: %s", string(bodyBytes))
	}

	// 8. Prompt optimizer system prompt & disabled 400 checks
	rec = httptest.NewRecorder()
	promptH.GetSystemPrompt(rec, httptest.NewRequest(http.MethodGet, "/api/prompt/optimizer-system-prompt", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"customized":false`) {
		t.Fatalf("GetSystemPrompt unexpected: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	promptH.UpdateSystemPrompt(rec, httptest.NewRequest(http.MethodPost, "/api/prompt/optimizer-system-prompt", strings.NewReader(`{"system_prompt":"Be concise"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"customized":true`) {
		t.Fatalf("UpdateSystemPrompt unexpected: %d %s", rec.Code, rec.Body.String())
	}

	if err := setStore.SetSettingValue(ctx, "ai_assistant_settings", `{"enabled":false}`); err != nil {
		t.Fatalf("SetSettingValue: %v", err)
	}
	rec = httptest.NewRecorder()
	promptH.Optimize(rec, httptest.NewRequest(http.MethodPost, "/api/prompt/optimize", strings.NewReader(`{"prompt":"cat"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when disabled, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	promptH.Health(rec, httptest.NewRequest(http.MethodPost, "/api/prompt/optimizer-health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"error"`) {
		t.Fatalf("expected 200 status=error from Health when disabled, got %d: %s", rec.Code, rec.Body.String())
	}
}
