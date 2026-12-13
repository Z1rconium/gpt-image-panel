package upstream

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

// TestExtractArtifactsGroupCancelAbortsSiblingDownloads (P1-5): a failing
// sibling download cancels the group context, so in-flight transfers of the
// remaining siblings stop promptly instead of running to completion while
// holding download budget.
func TestExtractArtifactsGroupCancelAbortsSiblingDownloads(t *testing.T) {
	pngBytes, _ := base64.StdEncoding.DecodeString(testPNG1x1B64)

	var inflight atomic.Int32
	releaseHang := make(chan struct{})
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/hang.png":
			inflight.Add(1)
			// Hold the transfer open until the caller's context is cancelled
			// (a sibling failure aborts it through the group context).
			select {
			case <-r.Context().Done():
			case <-releaseHang:
			case <-time.After(10 * time.Second):
			}
			inflight.Add(-1)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer fakeSrv.Close()
	defer close(releaseHang)

	svc := newUpstreamTestService(t, fakeSrv)

	data := []map[string]any{
		{"url": "https://cdn.example.com/ok.png"},
		{"url": "https://cdn.example.com/hang.png"},
		{"url": "https://cdn.example.com/fail.png"},
	}

	start := time.Now()
	_, err := svc.ExtractArtifactsFromUpstreamData(context.Background(), data, "", "png", nil, ExecutionHooks{
		StageTimer: observability.NewJobStageTimer(),
		UsageSink:  observability.NewUsageSink(),
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected the failing sibling to fail the extraction")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("in-flight sibling transfer was not aborted by the group failure (%.1fs)", elapsed.Seconds())
	}
}

// newUpstreamTestService builds a Service whose example.com hosts are rewritten
// onto the local test server.
func newUpstreamTestService(t *testing.T, srv *httptest.Server) *Service {
	t.Helper()
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := httpx.NewClientPool(cfg, httpx.WithTestOrigins(srv.URL, srv.URL))
	t.Cleanup(pool.Close)
	return NewService(config.NewStore(cfg), pool, nil)
}
