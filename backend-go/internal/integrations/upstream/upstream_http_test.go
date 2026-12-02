//go:build testhooks

package upstream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/diagnostics"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

const testPNG1x1B64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="

func newTestService(t *testing.T, handler http.HandlerFunc) (*Service, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("GO_TEST_REWRITE_EXAMPLE_HOSTS", "1")
	t.Setenv("GO_TEST_UPSTREAM_ORIGIN", srv.URL)

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := httpx.NewClientPool(cfg)
	t.Cleanup(pool.Close)
	return NewService(cfg, pool, nil), srv
}

func TestOpenAIGenerationsResponsesEditsAndChatHTTP(t *testing.T) {
	pngBytes, _ := base64.StdEncoding.DecodeString(testPNG1x1B64)
	svgPayload := `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64"><rect width="64" height="64" fill="red"/></svg>`
	svgB64 := base64.StdEncoding.EncodeToString([]byte(svgPayload))

	var mu sync.Mutex
	var recordedPaths []string
	var lastCT string

	svc, _ := newTestService(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		recordedPaths = append(recordedPaths, r.Method+" "+r.URL.Path)
		lastCT = r.Header.Get("Content-Type")
		mu.Unlock()

		switch r.URL.Path {
		case "/v2/images/generations":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if body["output_format"] == "svg" {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": svgB64}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 20, "total_tokens": 30},
				"data":  []any{map[string]any{"url": "https://cdn.example.com/img.png", "revised_prompt": "cat refined"}},
			})
		case "/img.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.image_generation_call.partial_image\",\"output_index\":0,\"partial_image_index\":0,\"partial_image_b64\":\""+testPNG1x1B64+"\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"image_generation_call\",\"result\":\""+testPNG1x1B64+"\"}],\"usage\":{\"total_tokens\":55}}}\n\n")
		case "/v1/images/edits":
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": testPNG1x1B64}}})
		default:
			http.NotFound(w, r)
		}
	})

	// 1. Non-/v1 versioned base URL + URL image download + usage capture
	req, _ := generation.DecodeGenerateRequest([]byte(`{"prompt":"cat"}`))
	sink := observability.NewUsageSink()
	timer := observability.NewJobStageTimer()
	var savedFilenames []string
	entries, err := svc.CallImageGenerationAPI(
		context.Background(), "https://api.example.com/v2", "sk-test", "/v1/images/generations",
		req, nil, "", false, 2, false, nil, ExecutionHooks{
			UsageSink:  sink,
			StageTimer: timer,
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				savedFilenames = append(savedFilenames, p.Filename)
				return &GalleryEntry{ID: p.ImageID, Filename: p.Filename, ImageURL: "/api/image/" + p.Filename}, nil
			},
		},
	)
	if err != nil {
		t.Fatalf("non-v1 generation failed: %v", err)
	}
	if len(entries) != 1 || sink.Usage()["total_tokens"] != float64(30) {
		t.Fatalf("unexpected entries or usage: entries=%+v usage=%+v", entries, sink.Usage())
	}

	// 2. GPT Image 2.6 SVG generation
	svgReq, _ := generation.DecodeGenerateRequest([]byte(`{"prompt":"logo","model":"gpt-image-2.6-flare","output_format":"svg"}`))
	entriesSVG, err := svc.CallImageGenerationAPI(
		context.Background(), "https://api.example.com/v2", "sk-test", "/v1/images/generations",
		svgReq, nil, "", false, 2, false, nil, ExecutionHooks{
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				if !strings.HasSuffix(p.Filename, ".svg") {
					t.Fatalf("expected .svg filename, got %s", p.Filename)
				}
				return &GalleryEntry{ID: p.ImageID, Filename: p.Filename, ImageURL: "/api/image/" + p.Filename}, nil
			},
		},
	)
	if err != nil || len(entriesSVG) != 1 {
		t.Fatalf("svg generation failed: %v", err)
	}

	// 3. /v1/responses streaming with partial preview callback
	respReq, _ := generation.DecodeGenerateRequest([]byte(`{"prompt":"streamed cat","stream":true}`))
	var partials int
	respSink := observability.NewUsageSink()
	_, err = svc.CallImageGenerationAPI(
		context.Background(), "https://api.example.com", "sk-test", "/v1/responses",
		respReq, nil, "", true, 1, false, nil, ExecutionHooks{
			UsageSink: respSink,
			Preview: func(idx int, mime string, data []byte, _ int) {
				if len(data) > 0 && mime == "image/png" && idx == 0 {
					partials++
				}
			},
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				return &GalleryEntry{ID: p.ImageID, Filename: p.Filename}, nil
			},
		},
	)
	if err != nil || partials != 1 || respSink.Usage()["total_tokens"] != float64(55) {
		t.Fatalf("responses stream failed: err=%v partials=%d usage=%+v", err, partials, respSink.Usage())
	}

	// 4. Multipart edit (/v1/images/edits)
	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "src.png")
	_ = os.WriteFile(srcPath, pngBytes, 0o600)
	maskPath := filepath.Join(tmpDir, "mask.png")
	_ = os.WriteFile(maskPath, pngBytes, 0o600)
	editReq, _ := generation.DecodeEditRequest([]byte(`{"prompt":"fix hat"}`))
	_, err = svc.CallImageEditAPI(
		context.Background(), "https://api.example.com", "sk-test", editReq,
		[]ImageEditSource{{TempPath: srcPath, Filename: "src.png", ContentType: "image/png", Width: 1, Height: 1}},
		nil, "", false, 2,
		&ImageEditSource{TempPath: maskPath, Filename: "mask.png", ContentType: "image/png", Width: 1, Height: 1},
		nil, nil, false,
		ExecutionHooks{
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				return &GalleryEntry{ID: p.ImageID, Filename: p.Filename}, nil
			},
		},
	)
	if err != nil {
		t.Fatalf("multipart edit failed: %v", err)
	}
	mu.Lock()
	ct := lastCT
	mu.Unlock()
	if !strings.Contains(ct, "multipart/form-data") {
		t.Fatalf("expected multipart Content-Type on edit, got %q", ct)
	}
}

func TestAsyncProviderCheckpointsAndCancelGuard(t *testing.T) {
	var submitCount, pollCount, cancelCount atomic.Int32
	var lastIdempKey string
	var mu sync.Mutex

	svc, _ := newTestService(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/submit":
			n := submitCount.Add(1)
			mu.Lock()
			lastIdempKey = r.Header.Get("X-Idem")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "job-42", "attempt": n})
		case r.Method == http.MethodGet && r.URL.Path == "/v2/status/job-42":
			c := pollCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if c < 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": "PENDING"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "DONE"})
		case r.Method == http.MethodGet && r.URL.Path == "/v2/result/job-42":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"images": []any{testPNG1x1B64}})
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/cancel/job-42":
			cancelCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	})

	providerCfg := map[string]any{
		"version": 2,
		"mode":    "async",
		"submit": map[string]any{
			"path":               "/v2/submit",
			"idempotency_header": "X-Idem",
			"body":               map[string]any{"prompt": "{{prompt}}"},
		},
		"poll": map[string]any{
			"task_id_path":     "$.id",
			"url_template":     "/v2/status/{{task_id}}",
			"status_path":      "$.state",
			"done":             []any{"DONE"},
			"failed":           []any{"FAIL"},
			"interval_seconds": 0.5,
			"timeout_seconds":  15,
		},
		"result": map[string]any{
			"task_id_path": "$.id",
			"url_template": "/v2/result/{{task_id}}",
			"images_path":  "$.images[*]",
			"image_kind":   "b64_json",
		},
		"cancel": map[string]any{
			"task_id_path": "$.id",
			"url_template": "/v2/cancel/{{task_id}}",
			"method":       "DELETE",
		},
	}

	req, _ := generation.DecodeGenerateRequest([]byte(`{"prompt":"async cat"}`))
	var phases []string
	var savedCheckpoint map[string]any
	diag := diagnostics.New(0)
	items, _, err := svc.RunAsyncProvider(
		context.Background(), "https://api.example.com", "sk-secret", providerCfg,
		req, "", false, nil, ExecutionHooks{
			Diagnostics: diag,
			Checkpoint: func(_ context.Context, st map[string]any) error {
				p, _ := st["phase"].(string)
				phases = append(phases, p)
				savedCheckpoint = st
				return nil
			},
		},
	)
	if err != nil {
		t.Fatalf("async provider run failed: %v", err)
	}
	if len(items) != 1 || submitCount.Load() != 1 || pollCount.Load() != 2 {
		t.Fatalf("unexpected counts: items=%d submit=%d poll=%d", len(items), submitCount.Load(), pollCount.Load())
	}
	if strings.Join(phases, ",") != "submitting,submitted" {
		t.Fatalf("unexpected checkpoint phases: %v", phases)
	}

	// Resume from "submitted" checkpoint -> must NOT call /v2/submit again!
	pollCount.Store(0)
	items2, _, err := svc.RunAsyncProvider(
		context.Background(), "https://api.example.com", "sk-secret", providerCfg,
		req, "", false, nil, ExecutionHooks{
			AsyncRemote: savedCheckpoint,
		},
	)
	if err != nil || len(items2) != 1 || submitCount.Load() != 1 {
		t.Fatalf("submitted resume failed or resubmitted: err=%v submit=%d", err, submitCount.Load())
	}

	// Resume from "submitting" checkpoint -> retries with the SAME idempotency key!
	_, _, err = svc.RunAsyncProvider(
		context.Background(), "https://api.example.com", "sk-secret", providerCfg,
		req, "", false, nil, ExecutionHooks{
			AsyncRemote: map[string]any{
				"phase":           "submitting",
				"api_url":         "https://api.example.com",
				"idempotency_key": "stable-idem-key-999",
			},
		},
	)
	if err != nil {
		t.Fatalf("submitting resume failed: %v", err)
	}
	mu.Lock()
	gotKey := lastIdempKey
	mu.Unlock()
	if gotKey != "stable-idem-key-999" {
		t.Fatalf("want stable-idem-key-999, got %q", gotKey)
	}

	// Context cancel when ShouldCancelRemote=false (shutdown) must NOT call /v2/cancel
	cctx, cancel := context.WithCancel(context.Background())
	pollCount.Store(0)
	_, _, _ = svc.RunAsyncProvider(
		cctx, "https://api.example.com", "sk-secret", providerCfg,
		req, "", false, nil, ExecutionHooks{
			Progress: func(stage, _ string) {
				if stage == "polling_provider" {
					cancel()
				}
			},
			ShouldCancelRemote: func(context.Context) bool { return false },
		},
	)
	if cancelCount.Load() != 0 {
		t.Fatalf("shutdown cancel must NOT cancel remotely, got cancelCount=%d", cancelCount.Load())
	}

	// Context cancel when ShouldCancelRemote=true MUST call /v2/cancel
	cctx2, cancel2 := context.WithCancel(context.Background())
	pollCount.Store(0)
	_, _, _ = svc.RunAsyncProvider(
		cctx2, "https://api.example.com", "sk-secret", providerCfg,
		req, "", false, nil, ExecutionHooks{
			Progress: func(stage, _ string) {
				if stage == "polling_provider" {
					cancel2()
				}
			},
			ShouldCancelRemote: func(context.Context) bool { return true },
		},
	)
	if cancelCount.Load() != 1 {
		t.Fatalf("user cancel must cancel remotely once, got cancelCount=%d", cancelCount.Load())
	}
}

func TestDataURLInURLFieldAndRedirectRejection(t *testing.T) {
	var mode atomic.Value
	mode.Store("png_data_url")

	unsafeSVGB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16"><script>alert(1)</script></svg>`))

	svc, _ := newTestService(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/images/generations":
			w.Header().Set("Content-Type", "application/json")
			switch mode.Load().(string) {
			case "png_data_url":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{map[string]any{"url": "data:image/png;base64," + testPNG1x1B64}},
				})
			case "unsafe_svg_data_url":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{map[string]any{"url": "data:image/svg+xml;base64," + unsafeSVGB64}},
				})
			case "redirect_to_data_url":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{map[string]any{"url": "https://cdn.example.com/redir-data"}},
				})
			case "http_url":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{map[string]any{"url": "http://other.example.com/img.png"}},
				})
			}
		case "/redir-data":
			w.Header().Set("Location", "data:image/png;base64,"+testPNG1x1B64)
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})

	req, err := generation.DecodeGenerateRequest([]byte(`{"prompt":"cat","response_format":"url"}`))
	if err != nil {
		t.Fatalf("decode request: %v", err)
	}

	// 1. response_format=url returning data:image/png;base64,... succeeds and reports decoding_b64_json stage
	var stages []string
	var mu sync.Mutex
	entries, err := svc.CallImageGenerationAPI(
		context.Background(), "https://api.example.com", "sk-test", "/v1/images/generations",
		req, nil, "", false, 2, false, nil, ExecutionHooks{
			Progress: func(stage, _ string) {
				mu.Lock()
				stages = append(stages, stage)
				mu.Unlock()
			},
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				if !strings.HasSuffix(p.Filename, ".png") {
					t.Fatalf("expected .png filename, got %s", p.Filename)
				}
				return &GalleryEntry{ID: p.ImageID, Filename: p.Filename, ImageURL: "/api/image/" + p.Filename}, nil
			},
		},
	)
	if err != nil || len(entries) != 1 {
		t.Fatalf("png data URL generation failed: err=%v entries=%+v", err, entries)
	}
	foundStage := false
	for _, st := range stages {
		if st == "decoding_b64_json" {
			foundStage = true
			break
		}
	}
	if !foundStage {
		t.Fatalf("expected decoding_b64_json progress stage, got %v", stages)
	}

	// 2. Unsafe SVG data URL must still be rejected by downstream SVG validation
	mode.Store("unsafe_svg_data_url")
	_, err = svc.CallImageGenerationAPI(
		context.Background(), "https://api.example.com", "sk-test", "/v1/images/generations",
		req, nil, "", false, 2, false, nil, ExecutionHooks{
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				t.Fatalf("unsafe SVG must not be persisted")
				return nil, nil
			},
		},
	)
	if err == nil {
		t.Fatal("expected unsafe SVG data URL to be rejected")
	}

	// 3. HTTP 302 redirect to data: URL must be rejected by ValidateImageURL
	mode.Store("redirect_to_data_url")
	_, err = svc.CallImageGenerationAPI(
		context.Background(), "https://api.example.com", "sk-test", "/v1/images/generations",
		req, nil, "", false, 2, false, nil, ExecutionHooks{
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				t.Fatalf("redirect to data URL must not be persisted")
				return nil, nil
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "Only HTTPS URLs are allowed for image URLs") {
		t.Fatalf("expected HTTPS URL error for 302 to data URL, got %v", err)
	}

	// 4. Plain http:// image URL must remain rejected
	mode.Store("http_url")
	_, err = svc.CallImageGenerationAPI(
		context.Background(), "https://api.example.com", "sk-test", "/v1/images/generations",
		req, nil, "", false, 2, false, nil, ExecutionHooks{
			PersistGallery: func(_ context.Context, p PersistGalleryParams) (*GalleryEntry, error) {
				t.Fatalf("http URL must not be persisted")
				return nil, nil
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "Only HTTPS URLs are allowed for image URLs") {
		t.Fatalf("expected HTTPS URL error for http URL, got %v", err)
	}
}
