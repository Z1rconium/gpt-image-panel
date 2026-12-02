package ssefeed

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

type pollBackoffGolden struct {
	Cases []struct {
		BaseInterval      float64 `json:"base_interval"`
		CurrentDelay      float64 `json:"current_delay"`
		Changed           bool    `json:"changed"`
		MaxBackoffSeconds float64 `json:"max_backoff_seconds"`
		NextDelay         float64 `json:"next_delay"`
	} `json:"cases"`
}

func TestPollBackoffGoldenVectors(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "poll_backoff.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g pollBackoffGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	for i, tc := range g.Cases {
		got := NextPollDelay(tc.BaseInterval, tc.CurrentDelay, tc.Changed, tc.MaxBackoffSeconds)
		if math.Abs(got-tc.NextDelay) > 1e-9 {
			t.Errorf("case %d: got %v want %v", i, got, tc.NextDelay)
		}
	}
}

func TestSSEConnectionCloseShieldedOnCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	m := observability.NewMetricsStore(64)
	database, err := db.Open(cfgStore, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	coord := coordination.NewStore(database)
	lim := NewLimiter(cfgStore, coord, m)

	reqCtx, cancel := context.WithCancel(context.Background())
	conn, err := OpenConnection(reqCtx, lim, "9.9.9.9")
	if err != nil {
		t.Fatalf("OpenConnection: %v", err)
	}
	cancel() // Simulate client HTTP disconnect!
	conn.Close(reqCtx)

	cnt, err := coord.CountActiveSSESlots(context.Background(), "9.9.9.9", time.Now().UTC())
	if err != nil || cnt != 0 {
		t.Fatalf("expected SSE slot released despite cancelled reqCtx, got cnt=%d err=%v", cnt, err)
	}
}

func openSSETestDB(t testing.TB, envMap map[string]string) (*config.Store, *coordination.Store, *observability.MetricsStore, func()) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		default:
			if envMap != nil {
				v, ok := envMap[k]
				return v, ok
			}
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	m := observability.NewMetricsStore(128)
	database, err := db.Open(cfgStore, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.EnsureSchema(context.Background()); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	return cfgStore, coordination.NewStore(database), m, func() { _ = database.Close() }
}

func TestInstanceTopologyDetectionAndHeartbeatCleanup(t *testing.T) {
	t.Parallel()
	_, coord, _, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	ctx := context.Background()
	now := time.Now().UTC()
	if err := coord.TouchWorkerHeartbeat(ctx, "go-self-1", 0, now); err != nil {
		t.Fatal(err)
	}

	topo := NewInstanceTopology("go-self-1", 60*time.Second)
	if topo.IsSingleInstance() {
		t.Fatal("expected conservative false before initial refresh")
	}

	single, err := topo.Refresh(ctx, coord, now)
	if err != nil || !single {
		t.Fatalf("expected single=true with only self heartbeat, got single=%v err=%v", single, err)
	}

	// Another active peer joins -> multi-instance mode.
	if err := coord.TouchWorkerHeartbeat(ctx, "go-peer-2", 1, now); err != nil {
		t.Fatal(err)
	}
	single, err = topo.Refresh(ctx, coord, now)
	if err != nil || single {
		t.Fatalf("expected single=false with active peer, got single=%v err=%v", single, err)
	}

	// Expired peer (>60s) -> returns to single-instance mode.
	single, err = topo.Refresh(ctx, coord, now.Add(65*time.Second))
	if err != nil || !single {
		t.Fatalf("expected single=true after peer expired, got single=%v err=%v", single, err)
	}

	// DeleteWorkerHeartbeat removes self row so a restarted PID won't treat old PID as peer.
	if err := coord.TouchWorkerHeartbeat(ctx, "go-peer-2", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := coord.DeleteWorkerHeartbeat(ctx, "go-peer-2"); err != nil {
		t.Fatal(err)
	}
	single, err = topo.Refresh(ctx, coord, now)
	if err != nil || !single {
		t.Fatalf("expected single=true after peer heartbeat deleted, got single=%v err=%v", single, err)
	}
}

func TestKeyedFeedInProcessBusAndMultiInstanceFallback(t *testing.T) {
	t.Parallel()
	cfgStore, _, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	var edgePolls atomic.Int32
	feed := NewKeyedFeed(
		"test",
		cfgStore,
		m,
		nil,
		"sse.poll_queries.test",
		50*time.Millisecond,
		func(ctx context.Context, keys []string) (map[string]string, error) {
			edgePolls.Add(1)
			out := make(map[string]string, len(keys))
			for _, k := range keys {
				out[k] = "v1"
			}
			return out, nil
		},
		func(ctx context.Context, key string) (Event, error) {
			return Event{Event: "job", Data: key}, nil
		},
	)

	topo := NewInstanceTopology("go-self-1", 60*time.Second)
	topo.UpdateOtherWorkers(0) // Single-instance mode
	feed.SetTopology(topo)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, unsub := feed.Subscribe(ctx, "job-1")
	defer unsub()

	// Publish delivers immediately over in-process bus without any SQLite polling.
	feed.Publish("job-1", Event{Event: "job", Data: "pushed"})
	select {
	case ev := <-ch:
		if ev.Data != "pushed" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for in-process publish")
	}

	time.Sleep(180 * time.Millisecond)
	if got := edgePolls.Load(); got != 0 {
		t.Fatalf("expected 0 SQLite edge polls in single-instance mode, got %d", got)
	}

	// Switch to multi-instance -> poller wakes up and resumes SQLite polling.
	topo.UpdateOtherWorkers(1)
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && edgePolls.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if edgePolls.Load() == 0 {
		t.Fatal("expected SQLite edge polling to resume in multi-instance mode")
	}

	// Rollback switch GO_SSE_INPROCESS_BUS=false forces SQLite polling even in single-instance mode.
	topo.UpdateOtherWorkers(0)
	offCfg := cfgStore.Load().Clone()
	offCfg.GoSSEInProcessBus = false
	cfgStore.Swap(offCfg)
	before := edgePolls.Load()
	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && edgePolls.Load() == before {
		time.Sleep(10 * time.Millisecond)
	}
	if edgePolls.Load() == before {
		t.Fatal("expected SQLite edge polling when GO_SSE_INPROCESS_BUS=false")
	}

	unsub()
	cancel()
	feed.Wait()
}

func TestSSELimiterSharesSlotsAcrossInstances(t *testing.T) {
	t.Parallel()
	cfgStore, coord, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	cfg := cfgStore.Load().Clone()
	cfg.MaxSSESubscribersPerIP = 1
	cfg.MaxSSESubscribersGlobal = 2
	cfgStore.Swap(cfg)

	ctx := context.Background()
	first := NewLimiter(cfgStore, coord, m)
	peer := NewLimiter(cfgStore, coord, m)
	conn, err := OpenConnection(ctx, first, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	if _, err := OpenConnection(ctx, peer, "192.0.2.1"); err == nil {
		t.Fatal("peer must count the first instance's slot for this IP")
	}
	peerConn, err := OpenConnection(ctx, peer, "192.0.2.2")
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close(ctx)
	if _, err := OpenConnection(ctx, first, "192.0.2.3"); err == nil {
		t.Fatal("first instance must count the peer's slot toward the global limit")
	}
	peerConn.Close(ctx)
	replacement, err := OpenConnection(ctx, first, "192.0.2.3")
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close(ctx)
}
