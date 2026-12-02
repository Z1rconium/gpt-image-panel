package visionpreviews

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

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
