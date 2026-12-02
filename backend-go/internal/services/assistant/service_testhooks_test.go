//go:build testhooks

package assistant

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const samplePNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAADklEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="

func configureMockAssistantRuntime(t *testing.T, st *settingsstore.Store, upstreamURL string) {
	t.Helper()
	t.Setenv("GO_TEST_REWRITE_EXAMPLE_HOSTS", "1")
	t.Setenv("GO_TEST_UPSTREAM_ORIGIN", upstreamURL)

	ctx := context.Background()
	if err := st.SavePromptOptimizerSettings(ctx, settingsstore.PromptOptimizerSettings{
		Enabled:        true,
		APIURL:         "https://api.example.com/v1/chat/completions",
		APIKey:         "sk-opt-secret",
		Model:          "gpt-4o-mini",
		TimeoutSeconds: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{
		Enabled:            true,
		VisionModel:        "gpt-4o-vision",
		AgentEnabled:       true,
		AgentModel:         "gpt-4o-agent",
		AgentMaxToolRounds: 4,
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Presets) > 0 {
		loaded.Presets[0].APIURL = "https://api.example.com"
		loaded.Presets[0].APIKey = "sk-preset-secret"
		loaded.Presets[0].DefaultModel = "gpt-image-1"
		_ = st.ReplaceSettings(ctx, loaded, time.Now().UTC())
	}
}

func TestAssistantEndToEndTextVisionOptimizeAndBatch(t *testing.T) {
	pngBytes, _ := base64.StdEncoding.DecodeString(samplePNGBase64)
	var seenUserPrompts []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/images/generations" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"b64_json": samplePNGBase64}},
			})
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		var userText string
		if len(msgs) > 1 {
			switch c := msgs[1].(map[string]any)["content"].(type) {
			case string:
				userText = c
			case []any:
				if len(c) > 0 {
					userText, _ = c[0].(map[string]any)["text"].(string)
				}
			}
		}
		seenUserPrompts = append(seenUserPrompts, userText)

		var outObj any
		switch {
		case strings.Contains(userText, `"ok"`), strings.Contains(userText, `Connectivity`):
			outObj = map[string]any{"ok": true}
		case strings.Contains(userText, `"rewrite_prompt"`):
			outObj = map[string]any{"rewritten_prompt": "cinematic golden hour meadow", "warnings": []string{}}
		case strings.Contains(userText, `"check_prompt"`):
			outObj = map[string]any{"score": 88, "summary": "Good clarity", "issues": []map[string]any{{"severity": "info", "message": "Add lens note", "suggestion": "50mm"}}, "warnings": []string{}}
		case strings.Contains(userText, `"prompt_variants"`):
			outObj = map[string]any{"variants": []map[string]any{{"title": "Warm", "prompt": "warm light", "angle": "color"}}, "warnings": []string{}}
		case strings.Contains(userText, `"recommend_generate_params"`):
			outObj = map[string]any{"model_name": "gpt-image-1", "size": "1024x1024", "quality": "high", "output_format": "png", "n": 4, "rationale": "fit", "warnings": []string{}}
		case strings.Contains(userText, `"diagnose_job"`):
			if strings.Contains(userText, "secret prompt") || strings.Contains(userText, "sk-preset-secret") {
				t.Errorf("secret or prompt leaked into diagnose user_prompt: %s", userText)
			}
			outObj = map[string]any{"summary": "Upstream rejected", "likely_causes": []string{"quota"}, "recommended_actions": []string{"retry"}, "warnings": []string{}}
		case strings.Contains(userText, `"plan_edit"`):
			outObj = map[string]any{"edit_prompt": "add glowing lantern", "source_requirements": []string{"base image"}, "suggested_size": "1024x1024", "confidence": 0.9, "next_action": "confirm", "warnings": []string{}}
		case strings.Contains(userText, `"describe_gallery_image"`):
			outObj = map[string]any{"description": "Minimal square", "warnings": []string{}}
		case strings.Contains(userText, `"prompt_gallery_image"`):
			outObj = map[string]any{"prompt": "solid tiny square", "warnings": []string{}}
		case strings.Contains(userText, `"analyze_gallery_image"`):
			outObj = map[string]any{
				"description": "Minimal square",
				"prompt":      "solid tiny square",
				"analysis":    map[string]any{"subjects": []string{"square"}, "style": "flat", "composition": "center", "lighting": "even", "colors": []string{"red"}},
				"warnings":    []string{},
			}
		case strings.Contains(userText, `"uploaded_image_prompt"`):
			outObj = map[string]any{"prompt": "uploaded scene prompt", "warnings": []string{}}
		case strings.Contains(userText, `"optimize_uploaded_image_prompt"`):
			outObj = map[string]any{"comparison_summary": "Closer lighting needed", "prompt": "refined red square lighting", "warnings": []string{}}
		default:
			outObj = map[string]any{"ok": true}
		}
		b, _ := json.Marshal(outObj)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   body["model"],
			"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]any{"content": string(b)}}},
		})
	}))
	defer srv.Close()

	_, _, st, gal, coord, ij, gj, svc := seedAssistantTestEnv(t, 2)
	configureMockAssistantRuntime(t, st, srv.URL)
	ctx := context.Background()

	health := svc.AssistantHealth(ctx, nil)
	if health.Status != "ok" {
		t.Fatalf("expected healthy probe, got %+v", health)
	}

	rw, err := svc.RewritePrompt(ctx, assistantschema.AssistantPromptRewriteRequest{Prompt: "meadow", TargetLanguage: "en"})
	if err != nil || rw.RewrittenPrompt != "cinematic golden hour meadow" {
		t.Fatalf("RewritePrompt=(%+v,%v)", rw, err)
	}

	chatPath := "/v1/chat/completions"
	rec, err := svc.RecommendGenerateParams(ctx, assistantschema.AssistantRecommendParamsRequest{Prompt: "meadow", APIPath: &chatPath})
	if err != nil || rec.Size != nil || rec.OutputFormat != nil || rec.N == nil || *rec.N != 1 {
		t.Fatalf("expected chat_completions clamping, got %+v err=%v", rec, err)
	}

	op := "generation"
	secPrompt := "secret prompt"
	sz := "1024x1024"
	_, _, _ = ij.UpsertGenerateJobGuarded(ctx, &ijstore.JobRecord{
		JobID:     "diag-1",
		Status:    "error",
		Operation: &op,
		Prompt:    &secPrompt,
		Size:      &sz,
		Error:     func() *string { s := "failed Bearer sk-preset-secret"; return &s }(),
		CreatedAt: "2026-01-01T00:00:00Z",
		UpdatedAt: "2026-01-01T00:00:00Z",
	})
	diag, err := svc.DiagnoseJob(ctx, "diag-1")
	if err != nil || diag.Summary != "Upstream rejected" {
		t.Fatalf("DiagnoseJob=(%+v,%v)", diag, err)
	}
	if _, hasPrompt := diag.SafeJob["prompt"]; hasPrompt {
		t.Fatalf("safe_job leaked prompt: %+v", diag.SafeJob)
	}

	_, err = gal.AddToGallery(ctx, pngBytes, "gal-1", "stored prompt", "2x2", "gal-1.png", nil)
	if err != nil {
		t.Fatalf("AddToGallery: %v", err)
	}

	an, err := svc.AnalyzeGalleryImage(ctx, "gal-1", "zh-CN")
	if err != nil || !an.Persisted || an.Prompt != "solid tiny square" {
		t.Fatalf("AnalyzeGalleryImage=(%+v,%v)", an, err)
	}
	meta, err := svc.GetGalleryMetadata(ctx, "gal-1")
	if err != nil || meta.Prompt != "solid tiny square" {
		t.Fatalf("GetGalleryMetadata=(%+v,%v)", meta, err)
	}

	opt, err := svc.OptimizeUploadedImagePrompt(ctx, pngBytes, "in.png", "image/png", "red square", "en")
	if err != nil || opt.Prompt != "refined red square lighting" || opt.TemporaryImage.B64 == "" {
		t.Fatalf("OptimizeUploadedImagePrompt=(%+v,%v)", opt, err)
	}

	batchStatus, err := svc.BatchAnalyzeGallery(ctx, assistantschema.AssistantGalleryBatchAnalyzeRequest{
		IDs:            []string{"gal-1"},
		TargetLanguage: "en",
	})
	if err != nil || batchStatus.Status != "queued" {
		t.Fatalf("BatchAnalyzeGallery=(%+v,%v)", batchStatus, err)
	}
	claimed, err := coord.ClaimNextGalleryJob(ctx, galleryjobs.KindAIAnalyze, "w1", time.Now().Add(time.Minute), time.Now(), 1, []string{galleryjobs.KindAIAnalyze})
	if err != nil || claimed == nil {
		t.Fatalf("ClaimNextGalleryJob=(%v,%v)", claimed, err)
	}
	if err := svc.RunAIAnalyzeJob(ctx, claimed, "w1"); err != nil {
		t.Fatalf("RunAIAnalyzeJob: %v", err)
	}
	finalJob, err := gj.GetJob(ctx, galleryjobs.KindAIAnalyze, batchStatus.JobID)
	if err != nil || finalJob.Status != "success" || finalJob.ExportedCount != 1 {
		t.Fatalf("unexpected final ai_analyze job: %+v err=%v", finalJob, err)
	}
}
