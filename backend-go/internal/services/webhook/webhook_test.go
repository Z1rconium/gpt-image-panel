package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

func TestWebhookPayloadSignatureAndValidation(t *testing.T) {
	cfg := &config.Config{WebhookSigningSecret: "short"}
	if _, err := ValidateJobWebhookURL(cfg, "https://example.com/hook"); err == nil || !strings.Contains(err.Error(), "32 bytes") {
		t.Fatalf("expected 32-byte signing secret error, got %v", err)
	}
	cfg.WebhookSigningSecret = strings.Repeat("x", 32)
	if _, err := ValidateJobWebhookURL(cfg, "http://example.com/hook"); err == nil {
		t.Fatal("expected HTTP webhook rejection")
	}

	job := generation.GenerateJobStatus{
		GenerateJobResponse: generation.GenerateJobResponse{
			JobID:  "j-1",
			Status: "error",
		},
		Images:       []generation.GenerateJobImage{},
		UnitStatuses: map[string]string{},
		StageTimings: map[string]float64{},
	}
	payload, err := BuildWebhookPayload(job, time.Unix(1700000000, 0).UTC())
	if err != nil {
		t.Fatalf("BuildWebhookPayload failed: %v", err)
	}
	if payload["event"] != "image.job.finished" || payload["error_code"] != "job_failed" || payload["correlation_id"] == "" {
		t.Fatalf("unexpected webhook payload: %+v", payload)
	}
	if _, hasWebhook := payload["webhook_url"]; hasWebhook {
		t.Fatal("webhook_url must not leak in payload")
	}

	body := []byte(`{"event":"image.job.finished"}`)
	sig := SignWebhookBody(cfg.WebhookSigningSecret, body, "1700000000")
	mac := hmac.New(sha256.New, []byte(cfg.WebhookSigningSecret))
	mac.Write([]byte("1700000000."))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	if sig != want {
		t.Fatalf("signature mismatch: %s != %s", sig, want)
	}
}

func TestWebhookDeliveryRetriesWithTestHooks(t *testing.T) {
	var calls atomic.Int32
	var gotSig string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		gotSig = r.Header.Get("X-Webhook-Signature")
		_, _ = io.ReadAll(r.Body)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := &config.Config{
		WebhookSigningSecret:  strings.Repeat("a", 32),
		WebhookTimeoutSeconds: 5,
		WebhookMaxAttempts:    2,
	}
	pool := httpx.NewClientPool(cfg, httpx.WithTestOrigins(srv.URL, srv.URL))
	defer pool.Close()
	svc := NewService(config.NewStore(cfg), pool, nil, observability.NewMetricsStore(256))
	svc.Deliver(t.Context(), "https://hooks.example.com/wh", generation.GenerateJobStatus{
		GenerateJobResponse: generation.GenerateJobResponse{JobID: "j-2", Status: "success"},
	})
	if calls.Load() != 2 || !strings.HasPrefix(gotSig, "sha256=") {
		t.Fatalf("expected 2 webhook attempts with sha256 sig, got calls=%d sig=%q", calls.Load(), gotSig)
	}
	_ = json.Marshal
}
