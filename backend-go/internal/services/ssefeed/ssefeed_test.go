package ssefeed

import (
	"context"
	"encoding/json"
	"errors"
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

	// Rollback switch GO_SSE_INPROCESS_BUS=false forces SQLite polling even in single-instance
	// mode. Swap the config before returning to single-instance mode: the topology change wakes
	// the poller, and a poller that observes the wake-up first parks in its 5s in-process-bus
	// sleep without ever seeing this rollback.
	offCfg := cfgStore.Load().Clone()
	offCfg.GoSSEInProcessBus = false
	cfgStore.Swap(offCfg)
	topo.UpdateOtherWorkers(0)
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

func TestSerializeSSEEventWireFormat(t *testing.T) {
	t.Parallel()

	data := map[string]any{"job_id": "j1", "html": "<b>&</b>"}
	frame, err := SerializeSSEEvent("job", data, nil)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	want := "event: job\ndata: {\"html\":\"<b>&</b>\",\"job_id\":\"j1\"}\n\n"
	if string(frame) != want {
		t.Fatalf("frame = %q, want %q", frame, want)
	}

	id := int64(42)
	withID, err := SerializeSSEEvent("delta", data, &id)
	if err != nil {
		t.Fatalf("serialize with id: %v", err)
	}
	wantID := "id: 42\nevent: delta\ndata: {\"html\":\"<b>&</b>\",\"job_id\":\"j1\"}\n\n"
	if string(withID) != wantID {
		t.Fatalf("frame = %q, want %q", withID, wantID)
	}

	nullFrame, err := SerializeSSEEvent("jobs", nil, nil)
	if err != nil {
		t.Fatalf("serialize nil: %v", err)
	}
	if string(nullFrame) != "event: jobs\ndata: null\n\n" {
		t.Fatalf("nil frame = %q", nullFrame)
	}
}

func newInProcessTestFeed(t *testing.T) *KeyedFeed {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return filepath.Join(dir, "app.sqlite3"), true
		case "DATA_DIR":
			return dir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return NewKeyedFeed(
		"test",
		config.NewStore(cfg),
		nil,
		nil,
		"",
		time.Second,
		func(context.Context, []string) (map[string]string, error) { return map[string]string{}, nil },
		func(context.Context, string) (Event, error) { return Event{}, nil },
	)
}

func TestPreparedEventReusesOnePayloadAcrossSubscribers(t *testing.T) {
	t.Parallel()

	feed := newInProcessTestFeed(t)
	_, unsubA := feed.Subscribe(context.Background(), "k")
	chB, unsubB := feed.Subscribe(context.Background(), "k")
	defer unsubA()
	defer unsubB()

	status := map[string]any{"job_id": "j1", "status": "running", "big": string(make([]byte, 128))}
	feed.Publish("k", Event{Event: "job", Data: status})

	// The edge poller may publish its own "missing" frame for the key first; only the
	// published job event is under test here.
	var got Event
	deadline := time.After(2 * time.Second)
	for got.Event != "job" {
		select {
		case ev := <-chB:
			if ev.Missing || ev.Event != "job" {
				continue
			}
			got = ev
		case <-deadline:
			t.Fatal("subscriber B received no job event")
		}
	}
	if got.Payload == nil || got.Digest == 0 || got.Version == 0 {
		t.Fatalf("published event was not prepared: %+v", got)
	}

	raw, err := SerializeEventFrame(got)
	if err != nil {
		t.Fatalf("serialize event: %v", err)
	}
	legacy, err := SerializeSSEEvent("job", status, nil)
	if err != nil {
		t.Fatalf("serialize legacy: %v", err)
	}
	if string(raw) != string(legacy) {
		t.Fatalf("prepared frame %q differs from legacy frame %q", raw, legacy)
	}

	digest, err := got.FrameDigest()
	if err != nil || digest != got.Digest {
		t.Fatalf("FrameDigest = %d, %v want %d", digest, err, got.Digest)
	}
	legacyDigest := PayloadDigest([]byte("{\"job_id\":\"j1\",\"status\":\"running\"}"))
	other := Event{Event: "job", Data: map[string]any{"job_id": "j1", "status": "running"}}
	otherDigest, err := other.FrameDigest()
	if err != nil || otherDigest != legacyDigest {
		t.Fatalf("unprepared FrameDigest = %d, %v want %d", otherDigest, err, legacyDigest)
	}
}

func TestPrepareAssignsIncreasingVersions(t *testing.T) {
	t.Parallel()

	feed := NewKeyedFeed("test", nil, nil, nil, "", time.Second, nil, nil)
	first := feed.Prepare(Event{Event: "job", Data: 1})
	second := feed.Prepare(Event{Event: "job", Data: 1})
	if first.Version == 0 || second.Version <= first.Version {
		t.Fatalf("versions not increasing: %d then %d", first.Version, second.Version)
	}
	if first.Digest != second.Digest {
		t.Fatalf("equal data produced different digests: %d vs %d", first.Digest, second.Digest)
	}
	missing := feed.Prepare(Event{Missing: true})
	if missing.Version != 0 || missing.Payload != nil {
		t.Fatalf("missing event should stay unprepared: %+v", missing)
	}
}

func fanoutBenchEvent() map[string]any {
	images := make([]map[string]any, 4)
	for i := range images {
		images[i] = map[string]any{
			"image_id":       "img-00000000-0000-4000-8000-000000000000",
			"image_url":      "/api/images/generated-0000000000000000.png",
			"revised_prompt": "a detailed prompt that is long enough to make the payload realistic for fanout",
		}
	}
	return map[string]any{
		"job_id":   "job-1",
		"status":   "running",
		"stage":    "waiting_for_api",
		"message":  "Generating images (1/4 completed)",
		"progress": 42.5,
		"images":   images,
	}
}

// BenchmarkSerializeSSEEventUnprepared measures the legacy path: every subscriber marshals
// the event data when it builds its own frame.
func BenchmarkSerializeSSEEventUnprepared(b *testing.B) {
	data := fanoutBenchEvent()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := SerializeSSEEvent("job", data, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSerializeEventFramePrepared measures the fanout path: the publisher encoded the
// payload once and every subscriber only appends the frame.
func BenchmarkSerializeEventFramePrepared(b *testing.B) {
	feed := NewKeyedFeed("bench", nil, nil, nil, "", time.Second, nil, nil)
	ev := feed.Prepare(Event{Event: "job", Data: fanoutBenchEvent()})
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := SerializeEventFrame(ev); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPrepareEvent measures the once-per-publication encode shared by all subscribers.
func BenchmarkPrepareEvent(b *testing.B) {
	feed := NewKeyedFeed("bench", nil, nil, nil, "", time.Second, nil, nil)
	data := fanoutBenchEvent()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		ev := feed.Prepare(Event{Event: "job", Data: data})
		if ev.Payload == nil {
			b.Fatal("payload not encoded")
		}
	}
}

func TestKeyedFeedPollerSurvivesTransientReadErrors(t *testing.T) {
	t.Parallel()
	cfgStore, _, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	var failures atomic.Int32
	feed := NewKeyedFeed(
		"test",
		cfgStore,
		m,
		nil,
		"",
		25*time.Millisecond,
		func(ctx context.Context, keys []string) (map[string]string, error) {
			if failures.Add(1) <= 2 {
				// Simulate SQLITE_BUSY-style transient read errors.
				return nil, errors.New("database is locked (5) (SQLITE_BUSY)")
			}
			out := make(map[string]string, len(keys))
			for _, k := range keys {
				out[k] = "edge-v1"
			}
			return out, nil
		},
		func(ctx context.Context, key string) (Event, error) {
			return Event{Event: "job", Data: "recovered"}, nil
		},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, unsub := feed.Subscribe(ctx, "job-1")
	defer unsub()

	// Before the resilience fix, the first readEdges error killed the
	// poller and this event never arrived; the feed stayed silent until a
	// new Subscribe happened to restart the poller.
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Missing {
				t.Fatalf("unexpected missing event: %+v", ev)
			}
			if ev.Data != "recovered" {
				t.Fatalf("unexpected event data: %v", ev.Data)
			}
			return
		case <-time.After(50 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("poller did not survive transient read errors: no event within 5s")
			}
		}
	}
}
