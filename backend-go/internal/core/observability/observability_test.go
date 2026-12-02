package observability

import (
	"strings"
	"testing"
)

func TestMetricsStoreAndPrometheusFormatting(t *testing.T) {
	t.Parallel()

	m := NewMetricsStore(100)
	m.Increment("gallery.requests", 2)
	m.Increment("gallery.requests", 0)
	m.Increment("image_jobs.generation.succeeded", 3)
	m.Increment("image_jobs.generation.failed", 1)
	m.ObserveMs("gallery.request", 10.25)
	m.ObserveMs("gallery.request", 20.5)
	m.ObserveMs("gallery.request", -1)

	snap := m.Snapshot()
	if snap.Counters["gallery.requests"] != 2 {
		t.Fatalf("expected gallery.requests=2, got %d", snap.Counters["gallery.requests"])
	}
	summary, ok := snap.TimingsMs["gallery.request"]
	if !ok || summary.Count != 2 || summary.P50 != 10.25 || summary.Max != 20.5 {
		t.Fatalf("unexpected timing summary: %+v", summary)
	}

	rates := FailureRates(snap.Counters)
	if rates["image_jobs.generation.failure_ratio"] != 0.25 {
		t.Fatalf("expected generation failure_ratio=0.25, got %v", rates["image_jobs.generation.failure_ratio"])
	}
	if rates["image_jobs.edit.failure_ratio"] != 0 {
		t.Fatalf("expected edit failure_ratio=0, got %v", rates["image_jobs.edit.failure_ratio"])
	}

	age := 0.0
	prom := FormatPrometheusMetrics(FullMetricsSnapshot{
		Enabled:   true,
		Counters:  snap.Counters,
		TimingsMs: snap.TimingsMs,
		Gauges:    map[string]float64{"workers.active": 1},
		Rates:     rates,
		WorkerID:  "go-host-1",
		Workers: []WorkerSnapshot{
			{
				WorkerID:   "go-host-1",
				AgeSeconds: &age,
				Snapshot: WorkerMetricsPayload{
					Counters: map[string]int64{"gallery.requests": 2},
					Gauges:   map[string]float64{"workers.active": 1},
					Rates:    rates,
				},
			},
		},
	}, "")

	for _, want := range []string{
		"# TYPE gpt_image_panel_gallery_requests_total counter",
		"gpt_image_panel_gallery_requests_total 2",
		"# TYPE gpt_image_panel_workers_active gauge",
		"gpt_image_panel_workers_active 1",
		"gpt_image_panel_gallery_request_count 2",
		"gpt_image_panel_gallery_request_p50_ms 10.25",
		`gpt_image_panel_worker_snapshot_age_seconds{worker_id="go-host-1"} 0`,
		`gpt_image_panel_worker_gallery_requests_total{worker_id="go-host-1"} 2`,
	} {
		if !strings.Contains(prom, want) {
			t.Fatalf("expected prometheus output to contain %q, got:\n%s", want, prom)
		}
	}

	m.Reset()
	if len(m.Snapshot().Counters) != 0 {
		t.Fatal("expected reset to clear counters")
	}
}
