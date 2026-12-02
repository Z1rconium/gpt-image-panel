package coordination

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func openTestCoordStore(t *testing.T) (*Store, *db.DB) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	d, err := db.Open(config.NewStore(cfg), observability.NewMetricsStore(100), slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	return NewStore(d), d
}

func TestAccessLockoutAndIPv6Normalization(t *testing.T) {
	t.Parallel()

	s, _ := openTestCoordStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()

	if got := NormalizeAccessClientIP("2001:0db8:0000:0000:0000:0000:0000:0001"); got != "2001:db8::1" {
		t.Fatalf("unexpected compressed IPv6: %q", got)
	}

	for i := 1; i <= 5; i++ {
		c, err := s.RecordAccessFailure(ctx, "2001:0db8::1", 300, 100, now)
		if err != nil || c != i {
			t.Fatalf("RecordAccessFailure %d: got (%d, %v)", i, c, err)
		}
	}

	rem, err := s.GetAccessLockout(ctx, "2001:db8:0:0::1", 5, 300, now.Add(10*time.Second))
	if err != nil || rem < 289 || rem > 290 {
		t.Fatalf("expected ~290s lockout, got (%d, %v)", rem, err)
	}

	cleared, err := s.ClearAccessFailure(ctx, "2001:db8::1")
	if err != nil || !cleared {
		t.Fatalf("expected ClearAccessFailure=true, got (%v, %v)", cleared, err)
	}
	rem, err = s.GetAccessLockout(ctx, "2001:db8::1", 5, 300, now.Add(10*time.Second))
	if err != nil || rem != 0 {
		t.Fatalf("expected 0 lockout after clear, got (%d, %v)", rem, err)
	}
}

func TestRefreshRuntimeCoordinationMetrics(t *testing.T) {
	t.Parallel()

	s, _ := openTestCoordStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	payload := observability.WorkerMetricsPayload{
		Counters:  map[string]int64{"gallery.requests": 7},
		Gauges:    map[string]float64{"workers.active": 1},
		Rates:     map[string]float64{},
		TimingsMs: map[string]observability.TimingSummary{},
	}
	res, err := s.RefreshRuntimeCoordinationMetrics(ctx, "go-test-1", payload, now)
	if err != nil {
		t.Fatalf("RefreshRuntimeCoordinationMetrics: %v", err)
	}
	if len(res.Workers) != 1 || res.Workers[0].WorkerID != "go-test-1" {
		t.Fatalf("unexpected workers: %+v", res.Workers)
	}
	if res.Workers[0].Snapshot.Counters["gallery.requests"] != 7 {
		t.Fatalf("unexpected worker counters: %+v", res.Workers[0].Snapshot.Counters)
	}
}
