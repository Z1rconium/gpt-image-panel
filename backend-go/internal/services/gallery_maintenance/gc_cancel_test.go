package gallerymaintenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRunGalleryFileGCCancelWaitsForScanAndReleasesLease proves that a
// cancelled cycle keeps every file intact, holds the GC lease until the scan
// goroutine has exited, and only then releases ownership.
func TestRunGalleryFileGCCancelWaitsForScanAndReleasesLease(t *testing.T) {
	svc, cfgStore, database, coord, _, _ := newTestMaintHarness(t)
	cfg := cfgStore.Load()
	background := context.Background()

	// One referenced image plus stale orphans in both directories.
	insertEntryAndWriteFile(t, database, cfg.ImagesDir, "gc-keep", "gc-keep.png", tinyPNG)
	orphanImage := filepath.Join(cfg.ImagesDir, "gc-orphan.png")
	orphanThumb := filepath.Join(cfg.ThumbnailsDir, "gc-orphan-thumb.webp")
	for _, path := range []string{orphanImage, orphanThumb} {
		if err := os.WriteFile(path, tinyPNG, 0o644); err != nil {
			t.Fatalf("write orphan: %v", err)
		}
		old := time.Now().Add(-10 * time.Minute)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}

	// Hold the scan goroutine mid-flight so the cancellation lands while the
	// cycle is provably still running.
	started := make(chan struct{})
	release := make(chan struct{})
	svc.gcScanStartHook = func() {
		close(started)
		<-release
	}

	ctx, cancel := context.WithCancel(background)
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- svc.RunGalleryFileGC(ctx, "worker-a", 0) }()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("GC scan never started")
	}

	// While the scan is still running the lease must stay with worker-a.
	now := time.Now().UTC()
	stolen, err := coord.AcquireBackgroundLease(background, "gallery_file_gc", "worker-b", now.Add(2*time.Minute), now, nil)
	if err != nil {
		t.Fatalf("AcquireBackgroundLease probe: %v", err)
	}
	if stolen {
		t.Fatal("GC lease was released while the scan was still running")
	}

	cancel()
	close(release)
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunGalleryFileGC = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunGalleryFileGC did not return after cancellation")
	}

	// Ownership must be released once the scan has exited.
	deadline := time.Now().Add(5 * time.Second)
	for {
		now = time.Now().UTC()
		acquired, err := coord.AcquireBackgroundLease(background, "gallery_file_gc", "worker-b", now.Add(2*time.Minute), now, nil)
		if err != nil {
			t.Fatalf("AcquireBackgroundLease after cancel: %v", err)
		}
		if acquired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("GC lease not released after the scan exited")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The cancelled cycle must not have deleted anything.
	for _, path := range []string{filepath.Join(cfg.ImagesDir, "gc-keep.png"), orphanImage, orphanThumb} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("cancelled cycle removed %s: %v", path, err)
		}
	}
}
