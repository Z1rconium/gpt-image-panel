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

func TestSSELimiterInMemoryModeLimitsAndFallback(t *testing.T) {
	t.Parallel()
	cfgStore, coord, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	cfg := cfgStore.Load().Clone()
	cfg.MaxSSESubscribersPerIP = 2
	cfg.MaxSSESubscribersGlobal = 3
	cfgStore.Swap(cfg)

	topo := NewInstanceTopology("go-self-1", 60*time.Second)
	topo.UpdateOtherWorkers(0) // Single-instance mode

	lim := NewLimiter(cfgStore, coord, m)
	lim.SetTopology(topo)

	ctx := context.Background()
	c1, err := OpenConnection(ctx, lim, "1.1.1.1")
	if err != nil {
		t.Fatalf("OpenConnection 1: %v", err)
	}
	c2, err := OpenConnection(ctx, lim, "1.1.1.1")
	if err != nil {
		t.Fatalf("OpenConnection 2: %v", err)
	}
	// Per-IP limit (2) blocks 3rd from 1.1.1.1.
	if _, err := OpenConnection(ctx, lim, "1.1.1.1"); err == nil {
		t.Fatal("expected per-IP 429 rejection in in-memory mode")
	}
	// Different IP succeeds (global count = 3).
	c3, err := OpenConnection(ctx, lim, "2.2.2.2")
	if err != nil {
		t.Fatalf("OpenConnection 3: %v", err)
	}
	// Global limit (3) blocks 4th.
	if _, err := OpenConnection(ctx, lim, "3.3.3.3"); err == nil {
		t.Fatal("expected global 429 rejection in in-memory mode")
	}
	if got := lim.ActiveCount(); got != 3 {
		t.Fatalf("ActiveCount=%d want 3", got)
	}

	// Verify 0 SQLite sse_slots rows were written.
	sqliteCnt, err := coord.CountActiveSSESlots(ctx, "", time.Now().UTC())
	if err != nil || sqliteCnt != 0 {
		t.Fatalf("expected 0 SQLite sse_slots in single-instance mode, got %d err=%v", sqliteCnt, err)
	}

	// Transition to multi-instance while c1/c2/c3 are open: new connections still respect combined quota!
	topo.UpdateOtherWorkers(1)
	if _, err := OpenConnection(ctx, lim, "4.4.4.4"); err == nil {
		t.Fatal("expected combined global quota to still reject 4th connection after transition")
	}

	c3.Close(ctx)
	c4, err := OpenConnection(ctx, lim, "4.4.4.4")
	if err != nil {
		t.Fatalf("expected SQLite slot acquire after c3 closed, got %v", err)
	}
	sqliteCnt, err = coord.CountActiveSSESlots(ctx, "", time.Now().UTC())
	if err != nil || sqliteCnt != 1 {
		t.Fatalf("expected 1 SQLite sse_slots row in multi-instance mode, got %d err=%v", sqliteCnt, err)
	}
	c4.Close(ctx)
	c1.Close(ctx)
	c2.Close(ctx)
	if got := lim.ActiveCount(); got != 0 {
		t.Fatalf("expected ActiveCount=0 after close, got %d", got)
	}

	// Rollback switch GO_SSE_INMEMORY_LIMITER=false forces SQLite even when single-instance.
	topo.UpdateOtherWorkers(0)
	offCfg := cfg.Clone()
	offCfg.GoSSEInMemoryLimiter = false
	cfgStore.Swap(offCfg)
	c5, err := OpenConnection(ctx, lim, "5.5.5.5")
	if err != nil {
		t.Fatalf("OpenConnection fallback: %v", err)
	}
	sqliteCnt, err = coord.CountActiveSSESlots(ctx, "", time.Now().UTC())
	if err != nil || sqliteCnt != 1 {
		t.Fatalf("expected SQLite sse_slots when GO_SSE_INMEMORY_LIMITER=false, got %d err=%v", sqliteCnt, err)
	}
	c5.Close(ctx)
}

func BenchmarkSSELimiter_SQLiteVsInMemory(b *testing.B) {
	ctx := context.Background()

	b.Run("SQLite", func(b *testing.B) {
		cfgStore, coord, m, cleanup := openSSETestDB(b, nil)
		defer cleanup()
		cfg := cfgStore.Load().Clone()
		cfg.MaxSSESubscribersGlobal = 10000
		cfg.MaxSSESubscribersPerIP = 10000
		cfgStore.Swap(cfg)

		lim := NewLimiter(cfgStore, coord, m)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			lease, err := lim.Acquire(ctx, "10.0.0.1")
			if err != nil {
				b.Fatal(err)
			}
			lim.Release(ctx, lease)
		}
	})

	b.Run("InMemory", func(b *testing.B) {
		cfgStore, coord, m, cleanup := openSSETestDB(b, nil)
		defer cleanup()
		cfg := cfgStore.Load().Clone()
		cfg.MaxSSESubscribersGlobal = 10000
		cfg.MaxSSESubscribersPerIP = 10000
		cfgStore.Swap(cfg)

		topo := NewInstanceTopology("go-bench-1", 60*time.Second)
		topo.UpdateOtherWorkers(0)
		lim := NewLimiter(cfgStore, coord, m)
		lim.SetTopology(topo)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			lease, err := lim.Acquire(ctx, "10.0.0.1")
			if err != nil {
				b.Fatal(err)
			}
			lim.Release(ctx, lease)
		}
	})
}
