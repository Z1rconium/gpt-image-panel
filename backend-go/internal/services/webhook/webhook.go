package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

const (
	UserAgent               = "gpt-image-panel-webhook"
	webhookResponseMaxBytes = 64 * 1024
	// P2-3: bounded work queue replaces one goroutine per delivery, which
	// let a burst of terminal transitions spawn hundreds of concurrent
	// deliveries. Workers share one queue; overflow drops the one-shot
	// delivery (its row was already popped) and is counted.
	webhookQueueCapacity = 1024
	webhookQueueWorkers  = 8
)

var allowedWebhookFields = map[string]bool{
	"job_id":             true,
	"status":             true,
	"stage":              true,
	"operation":          true,
	"id":                 true,
	"image_id":           true,
	"image_url":          true,
	"images":             true,
	"size":               true,
	"created_at":         true,
	"started_at":         true,
	"completed_at":       true,
	"updated_at":         true,
	"image_width":        true,
	"image_height":       true,
	"model":              true,
	"quality":            true,
	"output_format":      true,
	"output_compression": true,
	"response_format":    true,
	"n":                  true,
	"completed_count":    true,
	"success_count":      true,
	"failure_count":      true,
	"api_path":           true,
	"api_preset_name":    true,
	"duration":           true,
	"error":              true,
}

// webhookJob is one queued delivery.
type webhookJob struct {
	webhookURL string
	job        generation.GenerateJobStatus
}

// Service delivers signed one-shot image job completion webhooks and tracks background tasks.
type Service struct {
	cfgStore *config.Store
	pool     *httpx.ClientPool
	logger   *slog.Logger
	metrics  *observability.MetricsStore
	wg       sync.WaitGroup
	stopCtx  context.Context
	stopFn   context.CancelFunc

	queueOnce sync.Once
	queue     chan webhookJob
}

// startQueue lazily builds the bounded queue and its worker pool on the
// first async delivery.
func (s *Service) startQueue() {
	s.queueOnce.Do(func() {
		s.queue = make(chan webhookJob, webhookQueueCapacity)
		for i := 0; i < webhookQueueWorkers; i++ {
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				for {
					select {
					case j := <-s.queue:
						s.Deliver(s.stopCtx, j.webhookURL, j.job)
						continue
					default:
					}
					select {
					case j := <-s.queue:
						s.Deliver(s.stopCtx, j.webhookURL, j.job)
					case <-s.stopCtx.Done():
						return
					}
				}
			}()
		}
	})
}

// NewService constructs a webhook Service.
func NewService(cfgStore *config.Store, pool *httpx.ClientPool, logger *slog.Logger, metrics *observability.MetricsStore) *Service {
	stopCtx, stopFn := context.WithCancel(context.Background())
	return &Service{
		cfgStore: cfgStore,
		pool:     pool,
		logger:   logger,
		metrics:  metrics,
		stopCtx:  stopCtx,
		stopFn:   stopFn,
	}
}

// ValidateJobWebhookURL validates webhookURL (SSRF + >=32-byte WEBHOOK_SIGNING_SECRET).
func ValidateJobWebhookURL(cfg *config.Config, rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", nil
	}
	if _, err := httpx.PrepareOutgoingURL(trimmed, func(u string) error {
		return validators.ValidateWebhookURL(context.Background(), u, nil)
	}); err != nil {
		return "", &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
	}
	secret := ""
	if cfg != nil {
		secret = cfg.WebhookSigningSecret
	}
	if len([]byte(secret)) < 32 {
		return "", &domainerr.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "WEBHOOK_SIGNING_SECRET must contain at least 32 bytes",
		}
	}
	return trimmed, nil
}

// BuildWebhookPayload serializes non-nil allowed fields from job matching webhook_service.py.
func BuildWebhookPayload(job generation.GenerateJobStatus, now time.Time) (map[string]any, error) {
	rawJSON, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	var all map[string]any
	if err := json.Unmarshal(rawJSON, &all); err != nil {
		return nil, err
	}
	payload := make(map[string]any)
	for k := range allowedWebhookFields {
		if v, ok := all[k]; ok && v != nil {
			payload[k] = v
		}
	}
	payload["event"] = "image.job.finished"
	payload["delivered_at"] = utils.UTCNow(now)
	switch job.Status {
	case "partial_failure", "error", "upstream_error":
		payload["error_code"] = "job_failed"
		payload["correlation_id"] = utils.NewCorrelationID()
	}
	return payload, nil
}

// SignWebhookBody computes HMAC-SHA256 hex digest over "<timestamp>.<body>".
func SignWebhookBody(secret string, body []byte, timestamp string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// DeliverAsync enqueues a tracked background webhook delivery. The delivery
// stops retrying once Shutdown cancels the service context.
func (s *Service) DeliverAsync(webhookURL string, job generation.GenerateJobStatus) {
	if strings.TrimSpace(webhookURL) == "" {
		return
	}
	s.startQueue()
	select {
	case s.queue <- webhookJob{webhookURL: webhookURL, job: job}:
	default:
		// Bounded-queue overflow: the delivery is one-shot (its queued row
		// was already popped before this call), so it is dropped and
		// counted instead of blocking the terminal publisher.
		if s.metrics != nil {
			s.metrics.Increment("webhook.queue_dropped", 1)
		}
		if s.logger != nil {
			s.logger.Warn("Webhook queue overflow; delivery dropped", slog.String("job_id", job.JobID))
		}
	}
}

// Shutdown cancels in-flight webhook deliveries and waits for them to stop
// within ctx's budget. Deliveries are one-shot (the queued webhook row is
// popped before delivery), so draining prevents losing them on shutdown.
func (s *Service) Shutdown(ctx context.Context) {
	s.stopFn()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		// Deliveries that ignore cancellation (e.g. blocked in DNS) keep
		// running in the background; do not block shutdown on them.
	}
	// Whatever is still queued after the drain budget is dropped and
	// counted: workers exit with the stop context.
	if s.queue != nil {
		if n := len(s.queue); n > 0 && s.metrics != nil {
			s.metrics.Increment("webhook.queue_dropped", int64(n))
		}
	}
}

// Deliver synchronously sends one signed webhook payload with bounded retries and SSRF checks.
func (s *Service) Deliver(ctx context.Context, webhookURL string, job generation.GenerateJobStatus) {
	cfg := s.cfgStore.Load()
	targetURL, err := s.pool.PrepareWebhookURL(ctx, webhookURL)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("Webhook URL rejected before delivery", slog.String("job_id", job.JobID), slog.String("error", err.Error()))
		}
		return
	}
	payload, err := BuildWebhookPayload(job, time.Now().UTC())
	if err != nil {
		return
	}
	body, err := utils.MarshalNoEscapeHTML(payload)
	if err != nil {
		return
	}
	timestamp := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	sig := SignWebhookBody(cfg.WebhookSigningSecret, body, timestamp)

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("User-Agent", UserAgent)
	headers.Set("X-Webhook-Event", "image.job.finished")
	headers.Set("X-Webhook-Job-Id", job.JobID)
	headers.Set("X-Webhook-Timestamp", timestamp)
	if sig != "" {
		headers.Set("X-Webhook-Signature", "sha256="+sig)
	}

	client, err := s.pool.Get(httpx.TimeoutWebhook, "", true)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("Webhook HTTP client unavailable", slog.String("job_id", job.JobID), slog.String("error", err.Error()))
		}
		return
	}

	attempts := max(cfg.WebhookMaxAttempts, 1)
	var lastErr string
	for attempt := 1; attempt <= attempts; attempt++ {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
		if rerr != nil {
			lastErr = rerr.Error()
		} else {
			req.Header = headers.Clone()
			resp, derr := client.Do(req)
			if derr != nil {
				lastErr = redaction.RedactSensitiveText(derr.Error())
			} else {
				_, _ = io.CopyN(io.Discard, resp.Body, webhookResponseMaxBytes)
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					if s.logger != nil {
						s.logger.Info("Webhook delivered", slog.String("job_id", job.JobID), slog.Int("status", resp.StatusCode), slog.Int("attempt", attempt))
					}
					return
				}
				lastErr = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
		}
		if attempt < attempts {
			backoff := min(time.Duration(1<<(attempt-1))*time.Second, 4*time.Second)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
	if s.logger != nil {
		s.logger.Warn("Webhook delivery failed", slog.String("job_id", job.JobID), slog.Int("attempts", attempts), slog.String("error", lastErr))
	}
}
