package gateway

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/app"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func BenchmarkGatewayOverhead(b *testing.B) {
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.AllowUnauthenticated = true
	gw := New(&app.Container{CfgStore: config.NewStore(cfg)})
	handler := gw.Handler()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("GET /health status=%d", rec.Code)
		}
	}
}

func TestGatewayAddedLatencyP50Under1ms(t *testing.T) {
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.AllowUnauthenticated = true
	gw := New(&app.Container{CfgStore: config.NewStore(cfg)})
	handler := gw.Handler()

	// Warmup
	for i := 0; i < 20; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	}

	const samples = 200
	durations := make([]time.Duration, samples)
	for i := 0; i < samples; i++ {
		start := time.Now()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /health status=%d", rec.Code)
		}
		durations[i] = time.Since(start)
	}

	slices.Sort(durations)
	p50 := durations[samples/2]
	t.Logf("gateway /health p50=%v (race=%v)", p50, raceDetectorEnabled)
	if !raceDetectorEnabled && p50 >= time.Millisecond {
		t.Fatalf("gateway /health p50 latency %v >= 1ms", p50)
	}
}
