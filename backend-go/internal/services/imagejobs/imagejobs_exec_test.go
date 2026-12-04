package imagejobs

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func makeTinyPNGBytes(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestDispatcherEndToEndSyncStreamAsyncAndWebhook(t *testing.T) {
	pngB := makeTinyPNGBytes(t, color.RGBA{R: 120, G: 80, B: 200, A: 255})
	pngB64 := base64.StdEncoding.EncodeToString(pngB)
	webhookSecret := strings.Repeat("w", 32)

	var submitCount atomic.Int32
	var pollCount atomic.Int32
	var mu sync.Mutex
	var hookBody []byte
	var hookSig string
	var hookTS string
	hookDone := make(chan struct{}, 1)

	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/images/generations":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"b64_json": pngB64, "revised_prompt": "polished"}},
				"usage": map[string]any{
					"input_tokens":  100,
					"output_tokens": 200,
					"total_tokens":  300,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			ev1, _ := json.Marshal(map[string]any{
				"type":                "response.image_generation_call.partial_image",
				"partial_image_index": 0,
				"partial_image_b64":   pngB64,
			})
			_, _ = w.Write([]byte("event: response.image_generation_call.partial_image\ndata: " + string(ev1) + "\n\n"))
			if fl != nil {
				fl.Flush()
			}
			ev2, _ := json.Marshal(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"output": []map[string]any{{
						"type":           "image_generation_call",
						"result":         pngB64,
						"revised_prompt": "streamed",
					}},
				},
			})
			_, _ = w.Write([]byte("event: response.completed\ndata: " + string(ev2) + "\n\n"))
			if fl != nil {
				fl.Flush()
			}
		case r.Method == http.MethodPost && r.URL.Path == "/async/sub":
			submitCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "task-99"})
		case r.Method == http.MethodGet && r.URL.Path == "/async/poll/task-99":
			n := pollCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "pending"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "done",
				"images": []map[string]any{{"url": "https://cdn.example.com/out.png"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/out.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngB)
		case r.Method == http.MethodPost && r.URL.Path == "/hook":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			hookBody = body
			hookSig = r.Header.Get("X-Webhook-Signature")
			hookTS = r.Header.Get("X-Webhook-Timestamp")
			mu.Unlock()
			select {
			case hookDone <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeSrv.Close()

	svc, database, cfgStore, _ := newTestImageJobsServiceWithPool(t, map[string]string{
		"WEBHOOK_SIGNING_SECRET":               webhookSecret,
		"IMAGE_JOB_UNIT_POLL_INTERVAL_SECONDS": "0.05",
	}, httpx.WithTestOrigins(fakeSrv.URL, fakeSrv.URL))
	ctx := context.Background()
	now := utils.UTCNow(time.Now().UTC())

	stubEdges := func(context.Context, []string) (map[string]string, error) { return map[string]string{}, nil }
	stubEvent := func(context.Context, string) (ssefeed.Event, error) { return ssefeed.Event{Missing: true}, nil }
	jobFeed := ssefeed.NewKeyedFeed("job", cfgStore, svc.metrics, nil, "poll", 50*time.Millisecond, stubEdges, stubEvent)
	listFeed := ssefeed.NewKeyedFeed("list", cfgStore, svc.metrics, nil, "poll", 50*time.Millisecond, stubEdges, stubEvent)
	svc.SetSSEFeeds(jobFeed, listFeed)

	// Seed OpenAI & Async presets pointed at example.com
	err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO api_presets (id, name, api_url, api_key, api_path, default_model, default_response_format, supports_mask, prompt_guard, provider_kind, provider_config, position, created_at, updated_at)
			VALUES ('default', 'Default', 'https://api.example.com', 'sk-test', '/v1/images/generations', 'gpt-image-2', 'url', 1, 0, 'openai', NULL, 0, ?, ?)
			ON CONFLICT(id) DO UPDATE SET api_url = excluded.api_url, api_key = excluded.api_key`,
			now, now,
		); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `
			INSERT INTO api_presets (id, name, api_url, api_key, api_path, default_model, default_response_format, supports_mask, prompt_guard, provider_kind, provider_config, position, created_at, updated_at)
			VALUES ('p-async', 'AsyncEx', 'https://api.example.com', 'sk-async', '/v1/images/generations', 'vendor/m', 'url', 0, 0, 'async_json', ?, 5, ?, ?)`,
			`{"version":2,"auth":{"header":"Authorization","scheme":"Bearer"},"submit":{"path":"/async/sub","body":{"prompt":"{{prompt}}"}},"poll":{"task_id_path":"$.id","url_template":"/async/poll/{{task_id}}","status_path":"$.status","done":["done"],"failed":["err"],"interval_seconds":0.5,"timeout_seconds":10},"result":{"images_path":"$.images[*].url","image_kind":"url"}}`,
			now, now,
		)
		return err
	})
	if err != nil {
		t.Fatalf("seed presets: %v", err)
	}
	// Out-of-band SQL write: drop the settings cache so later loads see the seeded presets.
	svc.settings.InvalidateCachedSettings()

	dispCtx, cancelDisp := context.WithCancel(ctx)
	dispDone := make(chan struct{})
	go func() {
		defer close(dispDone)
		_ = svc.RunImageUnitDispatcher(dispCtx, "test-worker")
	}()
	defer func() {
		cancelDisp()
		<-dispDone
	}()

	// 1. Sync generation + webhook delivery
	op := "generation"
	n1 := 1
	whURL := "https://hooks.example.com/hook"
	presetDef := "default"
	jobSync := &ijstore.JobRecord{
		JobID: "j-sync", Status: "queued", Operation: &op, N: &n1, APIPresetID: &presetDef,
		WebhookURL: &whURL, CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := svc.store.EnqueueImageJob(ctx, jobSync, op, map[string]any{"prompt": "sunset", "n": 1}, 1, presetDef, "Default", "/v1/images/generations", nil, 0, 4, 10, 0); err != nil {
		t.Fatalf("enqueue sync: %v", err)
	}
	svc.Kick()

	select {
	case <-hookDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for webhook delivery")
	}

	mu.Lock()
	gotBody, gotSig, gotTS := append([]byte(nil), hookBody...), hookSig, hookTS
	mu.Unlock()
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	mac.Write([]byte(gotTS + "."))
	mac.Write(gotBody)
	if !strings.HasPrefix(gotSig, "sha256=") || strings.TrimPrefix(gotSig, "sha256=") != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("unexpected webhook HMAC signature %q for ts=%q", gotSig, gotTS)
	}

	// 2. Streaming /v1/responses job publishes preview SSE event + completes
	respFeedCh, unsubResp := jobFeed.Subscribe(ctx, "j-stream")
	defer unsubResp()
	respPath := "/v1/responses"
	streamFlag := true
	jobStream := &ijstore.JobRecord{
		JobID: "j-stream", Status: "queued", Operation: &op, N: &n1, APIPresetID: &presetDef,
		APIPath: &respPath, Streaming: &streamFlag, CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := svc.store.EnqueueImageJob(ctx, jobStream, op, map[string]any{"prompt": "stream", "api_path": "/v1/responses", "stream": true, "n": 1}, 1, presetDef, "Default", respPath, nil, 0, 4, 10, 0); err != nil {
		t.Fatalf("enqueue stream: %v", err)
	}
	svc.Kick()

	sawPreview, sawCompleted := false, false
	deadline := time.After(5 * time.Second)
	for !(sawPreview && sawCompleted) {
		select {
		case ev := <-respFeedCh:
			if ev.Missing {
				continue
			}
			if ev.Event == "preview" {
				sawPreview = true
			}
			if ev.Event == "job" {
				st, _ := ev.Data.(generation.GenerateJobStatus)
				if st.Status == "upstream_error" || st.Status == "error" || st.Status == "interrupted" || st.Status == "cancelled" {
					errTxt := ""
					if st.Error != nil {
						errTxt = *st.Error
					}
					t.Fatalf("stream job failed unexpectedly: status=%s err=%q", st.Status, errTxt)
				}
				if st.Status == "success" {
					sawCompleted = true
				}
			}
		case <-deadline:
			row, _ := svc.store.GetGenerateJob(ctx, "j-stream")
			t.Fatalf("stream events timeout: sawPreview=%v sawCompleted=%v row=%+v", sawPreview, sawCompleted, row)
		}
	}

	// 3. Async JSON job submit -> poll -> result -> download -> completed
	pAsync := "p-async"
	jobAsync := &ijstore.JobRecord{
		JobID: "j-async", Status: "queued", Operation: &op, N: &n1, APIPresetID: &pAsync, CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := svc.store.EnqueueImageJob(ctx, jobAsync, op, map[string]any{"prompt": "async", "n": 1}, 1, pAsync, "AsyncEx", "/v1/images/generations", nil, 0, 4, 10, 0); err != nil {
		t.Fatalf("enqueue async: %v", err)
	}
	svc.Kick()

	deadline = time.After(5 * time.Second)
	for {
		row, _ := svc.store.GetGenerateJob(ctx, "j-async")
		if row != nil && row.Status == "success" {
			break
		}
		if row != nil && (row.Status == "upstream_error" || row.Status == "error" || row.Status == "cancelled" || row.Status == "interrupted") {
			errTxt := ""
			if row.Error != nil {
				errTxt = *row.Error
			}
			t.Fatalf("async job failed: status=%s err=%q submits=%d polls=%d", row.Status, errTxt, submitCount.Load(), pollCount.Load())
		}
		select {
		case <-deadline:
			t.Fatalf("async job did not finish: %+v", row)
		case <-time.After(30 * time.Millisecond):
		}
	}
	if submitCount.Load() != 1 || pollCount.Load() < 2 {
		t.Fatalf("unexpected async counts: submits=%d polls=%d", submitCount.Load(), pollCount.Load())
	}
}
