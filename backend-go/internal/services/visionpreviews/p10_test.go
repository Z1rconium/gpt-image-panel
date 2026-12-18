package visionpreviews

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

func writeSizedPNG(t *testing.T, path string, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 11), G: 130, B: uint8(y * 9), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return buf.Bytes()
}

// TestVisionPreviewOversizeFileRejectedBeforeRead verifies the pre-read
// admission: a file that can never fit the raw-byte budget is rejected without
// being read and without holding budget units.
func TestVisionPreviewOversizeFileRejectedBeforeRead(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.VisionPreviewMemoryBudgetMB = 1
	cfgStore := config.NewStore(cfg)
	svc := NewService(cfgStore, observability.NewMetricsStore(64))

	var rawFires, decodeFires int
	svc.onRawReserved = func(int64) { rawFires++ }
	svc.onDecodeStart = func(int64) { decodeFires++ }

	big := filepath.Join(t.TempDir(), "big.png")
	writeSizedPNG(t, big, 4, 4)
	// Pad the file past the 1 MiB budget without making it a valid image
	// concern: the size check must fire before any byte is read.
	f, err := os.OpenFile(big, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 2*1024*1024)); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	p, err := svc.LoadPreviewDataURL(context.Background(), big)
	if err != nil || p != nil {
		t.Fatalf("LoadPreviewDataURL = (%+v, %v), want (nil, nil)", p, err)
	}
	if _, err := svc.PreparePreviewFromPath(context.Background(), big); err == nil || err.Error() != "Image preview exceeds the vision decode memory budget" {
		t.Fatalf("PreparePreviewFromPath error = %v, want the budget detail", err)
	}
	if rawFires != 0 || decodeFires != 0 {
		t.Fatalf("hooks fired for an over-limit file: raw=%d decode=%d", rawFires, decodeFires)
	}
	if used := svc.budget.usedNow(); used != 0 {
		t.Fatalf("budget leaked %d units", used)
	}
}

// TestVisionPreviewReservationOrdering asserts with hooks that the raw-byte
// reservation is held before the file is read and the full decode weight is
// reserved before decoding (P1-10).
func TestVisionPreviewReservationOrdering(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfgStore := config.NewStore(cfg)
	svc := NewService(cfgStore, observability.NewMetricsStore(64))

	path := filepath.Join(t.TempDir(), "small.png")
	raw := writeSizedPNG(t, path, 48, 24)

	probe, err := imaging.ProbeVisionImage(raw, "small.png", "image/png", 1024, 100_000_000)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	wantWeight := int64(probe.DraftWidth)*int64(probe.DraftHeight)*16 + int64(cfg.AIAssistantImageMaxBytes)*3

	var mu sync.Mutex
	var sequence []string
	rawHeld := int64(-1)
	decodeHeld := int64(-1)
	svc.onRawReserved = func(held int64) {
		mu.Lock()
		defer mu.Unlock()
		sequence = append(sequence, "raw")
		rawHeld = held
	}
	svc.onDecodeStart = func(held int64) {
		mu.Lock()
		defer mu.Unlock()
		sequence = append(sequence, "decode")
		decodeHeld = held
	}

	p, err := svc.LoadPreviewDataURL(context.Background(), path)
	if err != nil || p == nil || p.Bytes <= 0 {
		t.Fatalf("LoadPreviewDataURL = (%+v, %v)", p, err)
	}
	mu.Lock()
	if len(sequence) != 2 || sequence[0] != "raw" || sequence[1] != "decode" {
		seq := append([]string(nil), sequence...)
		mu.Unlock()
		t.Fatalf("hook sequence = %v, want [raw decode]", seq)
	}
	if rawHeld != int64(len(raw)) {
		held := rawHeld
		mu.Unlock()
		t.Fatalf("raw reservation held %d, want the file size %d", held, len(raw))
	}
	if decodeHeld != wantWeight {
		held := decodeHeld
		mu.Unlock()
		t.Fatalf("decode reservation held %d, want the decode weight %d", held, wantWeight)
	}
	mu.Unlock()

	// The bytes path reserves before decoding too.
	svc.ClearCache()
	mu.Lock()
	sequence = nil
	decodeHeld = -1
	mu.Unlock()
	if _, err := svc.PreparePreviewFromBytes(context.Background(), raw, "small.png", "image/png"); err != nil {
		t.Fatalf("PreparePreviewFromBytes: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sequence) != 2 || sequence[0] != "raw" || sequence[1] != "decode" {
		t.Fatalf("bytes-path hook sequence = %v, want [raw decode]", sequence)
	}
	if decodeHeld != wantWeight {
		t.Fatalf("bytes-path decode reservation held %d, want %d", decodeHeld, wantWeight)
	}
	if used := svc.budget.usedNow(); used != 0 {
		t.Fatalf("budget leaked %d units", used)
	}
}

// TestVisionPreviewFileGrownSinceStat covers the limit+1 read: a file that
// grew after the stat is rejected instead of being buffered unreserved.
func TestVisionPreviewFileGrownSinceStat(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfgStore := config.NewStore(cfg)
	svc := NewService(cfgStore, observability.NewMetricsStore(64))

	path := filepath.Join(t.TempDir(), "grow.png")
	raw := writeSizedPNG(t, path, 8, 8)

	// Stale size (too small): the bounded read sees more bytes than reserved.
	if _, err := svc.readPreviewFileBounded(context.Background(), path, int64(len(raw)-4)); err == nil {
		t.Fatal("expected a changed-file rejection for a stale stat size")
	}
	// Exact size: the read returns the full file.
	read, err := svc.readPreviewFileBounded(context.Background(), path, int64(len(raw)))
	if err != nil {
		t.Fatalf("bounded read: %v", err)
	}
	if read.skipped || string(read.raw) != string(raw) {
		t.Fatalf("bounded read mismatch: skipped=%v len=%d want %d", read.skipped, len(read.raw), len(raw))
	}
	read.lease.release()
	if used := svc.budget.usedNow(); used != 0 {
		t.Fatalf("budget leaked %d units after release", used)
	}
}

// TestVisionPreviewSameKeySharingPreserved verifies concurrent same-key loads
// share one decode while the raw reservation is held during the read window.
func TestVisionPreviewSameKeySharingPreserved(t *testing.T) {
	t.Parallel()
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.ImageCPUConcurrency = 1
	cfgStore := config.NewStore(cfg)
	svc := NewService(cfgStore, observability.NewMetricsStore(64))

	path := filepath.Join(t.TempDir(), "shared.png")
	writeSizedPNG(t, path, 24, 24)

	// Hold the CPU slot so the first decode blocks after reserving its budget;
	// the second same-key caller must join the flight instead of reading.
	if !svc.acquireCPU(context.Background()) {
		t.Fatal("failed to hold the CPU slot")
	}

	type result struct {
		p   *LoadedPreview
		err error
	}
	resA := make(chan result, 1)
	resB := make(chan result, 1)
	go func() {
		p, err := svc.LoadPreviewDataURL(context.Background(), path)
		resA <- result{p, err}
	}()
	// Wait until the flight exists and its budget is reserved.
	deadline := time.Now().Add(2 * time.Second)
	for {
		svc.cacheMu.Lock()
		nFlights := len(svc.flights)
		svc.cacheMu.Unlock()
		held := svc.budget.usedNow()
		if nFlights == 1 && held > 0 {
			break
		}
		if time.Now().After(deadline) {
			svc.releaseCPU()
			t.Fatal("timed out waiting for the reserved in-flight read")
		}
		time.Sleep(2 * time.Millisecond)
	}
	go func() {
		p, err := svc.LoadPreviewDataURL(context.Background(), path)
		resB <- result{p, err}
	}()

	// Hold the CPU slot until B has actually JOINED A's in-flight decode.
	// Releasing it as soon as the raw budget appeared let A finish and cache
	// before B looked, turning the expected shared decode into a cache hit
	// (flaky under load). While the slot is held A cannot finish, so its
	// flight stays open for B to join.
	deadline = time.Now().Add(2 * time.Second)
	for {
		svc.cacheMu.Lock()
		joined := false
		for _, call := range svc.flights {
			if call.waiters >= 2 {
				joined = true
				break
			}
		}
		svc.cacheMu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			svc.releaseCPU()
			t.Fatal("timed out waiting for the second caller to join the in-flight decode")
		}
		time.Sleep(2 * time.Millisecond)
	}

	svc.releaseCPU()
	gotA := <-resA
	gotB := <-resB
	if gotA.err != nil || gotB.err != nil || gotA.p == nil || gotB.p == nil {
		t.Fatalf("shared loads: A=(%+v,%v) B=(%+v,%v)", gotA.p, gotA.err, gotB.p, gotB.err)
	}
	if gotA.p.DataURL != gotB.p.DataURL {
		t.Fatal("same-key callers must observe the same preview")
	}
	snap := svc.metrics.Snapshot()
	if snap.Counters["vision_preview.decodes"] != 1 || snap.Counters["vision_preview.shared_decodes"] != 1 {
		t.Fatalf("unexpected metrics: %+v", snap.Counters)
	}
	if used := svc.budget.usedNow(); used != 0 {
		t.Fatalf("budget leaked %d units", used)
	}
}
