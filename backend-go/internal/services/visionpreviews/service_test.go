package visionpreviews

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

func TestVisionPreviewCacheAndBudget(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(64)
	svc := NewService(cfgStore, metrics)

	img := image.NewNRGBA(image.Rect(0, 0, 40, 20))
	for y := 0; y < 20; y++ {
		for x := 0; x < 40; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 10, G: 200, B: 50, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	path := filepath.Join(t.TempDir(), "sample.png")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	p1, err := svc.LoadPreviewDataURL(context.Background(), path)
	if err != nil || p1 == nil || p1.Bytes <= 0 {
		t.Fatalf("first LoadPreviewDataURL failed: %+v, %v", p1, err)
	}
	p2, err := svc.LoadPreviewDataURL(context.Background(), path)
	if err != nil || p2 == nil || p2.DataURL != p1.DataURL {
		t.Fatalf("second LoadPreviewDataURL cache miss: %+v, %v", p2, err)
	}
	snap := metrics.Snapshot()
	if snap.Counters["vision_preview.decodes"] != 1 || snap.Counters["vision_preview.cache_hits"] != 1 {
		t.Fatalf("unexpected metrics: %+v", snap.Counters)
	}

	// Exceed budget (1 MB budget vs >3 MB weight)
	smallCfg := cfg.Clone()
	smallCfg.VisionPreviewMemoryBudgetMB = 1
	cfgStore.Swap(smallCfg)
	svc.ClearCache()
	p3, err := svc.LoadPreviewDataURL(context.Background(), path)
	if err != nil || p3 != nil {
		t.Fatalf("expected budget skip (nil, nil), got (%+v, %v)", p3, err)
	}
	if _, err := svc.PreparePreviewFromPath(context.Background(), path); err == nil {
		t.Fatal("expected PreparePreviewFromPath to fail on budget exceed")
	}
}

func TestWeightSemaphoreCancellationAndWake(t *testing.T) {
	t.Parallel()

	// Cancellation propagates without consuming a slot.
	ctx, cancel := context.WithCancel(context.Background())
	sem := &weightSemaphore{}
	cancel()
	if res, _ := sem.acquire(ctx, 1, func() int64 { return 2 }); res != semCancelled {
		t.Fatalf("expected semCancelled, got %v", res)
	}
	if sem.usedNow() != 0 {
		t.Fatalf("cancelled acquire must not hold units, got %d", sem.usedNow())
	}

	// Too-heavy weights are rejected instead of blocking.
	if res, _ := sem.acquire(context.Background(), 3, func() int64 { return 2 }); res != semTooHeavy {
		t.Fatalf("expected semTooHeavy, got %v", res)
	}

	// Waiters wake on release and capacity changes apply on wakeup.
	if res, _ := sem.acquire(context.Background(), 2, func() int64 { return 2 }); res != semAcquired {
		t.Fatalf("expected semAcquired, got %v", res)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	// Acquire the last unit from a goroutine: with the semaphore full it must
	// block. Release only AFTER the waiter has actually blocked (registered its
	// notify channel); releasing earlier let the acquire succeed immediately
	// with waited=false, which made this test flaky under load.
	type acquireOutcome struct {
		res    semResult
		waited bool
	}
	outcomeCh := make(chan acquireOutcome, 1)
	go func() {
		res, waited := sem.acquire(waitCtx, 1, func() int64 { return 2 })
		outcomeCh <- acquireOutcome{res, waited}
	}()
	blockedDeadline := time.Now().Add(5 * time.Second)
	for {
		sem.mu.Lock()
		blocked := sem.notify != nil
		sem.mu.Unlock()
		if blocked {
			break
		}
		if time.Now().After(blockedDeadline) {
			t.Fatal("waiter never blocked on the full semaphore")
		}
		time.Sleep(time.Millisecond)
	}
	sem.release(2)
	outcome := <-outcomeCh
	if outcome.res != semAcquired || !outcome.waited {
		t.Fatalf("expected woken semAcquired, got %v waited=%v", outcome.res, outcome.waited)
	}
	sem.release(1)
	if sem.usedNow() != 0 {
		t.Fatalf("expected zero used units after release, got %d", sem.usedNow())
	}
}

func TestVisionPreviewCPUSlotsHonourContext(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfgStore := config.NewStore(cfg)
	svc := NewService(cfgStore, observability.NewMetricsStore(64))

	// Cancelled contexts never take a CPU slot, even when one is free.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if svc.acquireCPU(ctx) {
		t.Fatal("expected acquireCPU to fail for cancelled context")
	}
	if svc.cpu.usedNow() != 0 {
		t.Fatalf("expected zero held CPU slots, got %d", svc.cpu.usedNow())
	}

	// Exhaust slots, then confirm cancellation returns promptly instead of queueing.
	if !svc.acquireCPU(context.Background()) {
		t.Fatal("expected first background acquireCPU to succeed")
	}
	start := time.Now()
	if svc.acquireCPU(ctx) {
		t.Fatal("expected queued acquireCPU on cancelled context to fail")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cancellation took too long: %s", time.Since(start))
	}
	svc.releaseCPU()
	if svc.cpu.usedNow() != 0 {
		t.Fatalf("expected zero held CPU slots after release, got %d", svc.cpu.usedNow())
	}
}

func TestLoadPreviewDataURLCancelDoesNotPoisonSharedWaiters(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.ImageCPUConcurrency = 1
	cfgStore := config.NewStore(cfg)
	svc := NewService(cfgStore, observability.NewMetricsStore(64))

	img := image.NewNRGBA(image.Rect(0, 0, 24, 24))
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	path := filepath.Join(t.TempDir(), "shared.png")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	// Hold the sole CPU slot so both callers join the same in-flight decode and wait.
	if !svc.acquireCPU(context.Background()) {
		t.Fatal("failed to hold CPU slot")
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	type callRes struct {
		p   *LoadedPreview
		err error
	}
	resA := make(chan callRes, 1)
	resB := make(chan callRes, 1)

	go func() {
		p, err := svc.LoadPreviewDataURL(ctxA, path)
		resA <- callRes{p: p, err: err}
	}()
	// Wait until flight is registered by caller A before starting caller B.
	deadline := time.Now().Add(2 * time.Second)
	for {
		svc.cacheMu.Lock()
		nFlights := len(svc.flights)
		svc.cacheMu.Unlock()
		if nFlights == 1 {
			break
		}
		if time.Now().After(deadline) {
			svc.releaseCPU()
			t.Fatal("timed out waiting for caller A flight")
		}
		time.Sleep(2 * time.Millisecond)
	}

	go func() {
		p, err := svc.LoadPreviewDataURL(context.Background(), path)
		resB <- callRes{p: p, err: err}
	}()
	// Wait until caller B has joined the flight (waiters == 2).
	deadline = time.Now().Add(2 * time.Second)
	for {
		svc.cacheMu.Lock()
		var waiters int
		for _, c := range svc.flights {
			waiters = c.waiters
		}
		svc.cacheMu.Unlock()
		if waiters == 2 {
			break
		}
		if time.Now().After(deadline) {
			svc.releaseCPU()
			t.Fatal("timed out waiting for caller B to join flight")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Cancel caller A, then release the CPU slot; caller B must still receive a decoded preview.
	cancelA()
	gotA := <-resA
	if !errors.Is(gotA.err, context.Canceled) || gotA.p != nil {
		svc.releaseCPU()
		t.Fatalf("caller A expected (nil, context.Canceled), got (%+v, %v)", gotA.p, gotA.err)
	}

	svc.releaseCPU()
	gotB := <-resB
	if gotB.err != nil || gotB.p == nil || gotB.p.Bytes <= 0 {
		t.Fatalf("caller B poisoned by caller A cancel: (%+v, %v)", gotB.p, gotB.err)
	}

	// Verify cancelling the sole waiter still cancels the underlying wait promptly.
	svc.ClearCache()
	if !svc.acquireCPU(context.Background()) {
		t.Fatal("failed to hold CPU slot for sole-waiter test")
	}
	defer svc.releaseCPU()
	ctxSole, cancelSole := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancelSole()
	}()
	pSole, errSole := svc.LoadPreviewDataURL(ctxSole, path)
	if !errors.Is(errSole, context.Canceled) || pSole != nil {
		t.Fatalf("sole waiter expected (nil, context.Canceled), got (%+v, %v)", pSole, errSole)
	}
}
