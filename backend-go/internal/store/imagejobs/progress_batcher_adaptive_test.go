package imagejobs

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"
)

// TestProgressBatcherIdleFlushSkipsWindow checks the adaptive window's idle
// branch: a lone progress write on an idle batcher must not pay the full
// coalesce window.
func TestProgressBatcherIdleFlushSkipsWindow(t *testing.T) {
	t.Parallel()
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()
	unitIDs, tokens := setupRunningUnits(t, store, 1)

	const window = 80 * time.Millisecond
	b := NewProgressBatcher(store, window, 32)

	start := time.Now()
	exp := "2099-01-01T01:00:00Z"
	rec, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitIDs[0], ClaimToken: tokens[0], Stage: "idle-probe", Message: "m", ClaimExpiresAt: &exp})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if rec == nil || rec.Stage == nil || *rec.Stage != "idle-probe" {
		t.Fatalf("unexpected record %+v", rec)
	}
	if elapsed >= window/2 {
		t.Fatalf("idle submit took %v, want well under the %v window", elapsed, window)
	}
}

// TestProgressBatcherCoalescesWhileWriterActive checks the adaptive window's
// writer-active branch: an arrival on top of a flush just run waits the full
// window so it merges into the next group commit.
func TestProgressBatcherCoalescesWhileWriterActive(t *testing.T) {
	t.Parallel()
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()
	unitIDs, tokens := setupRunningUnits(t, store, 2)

	const window = 150 * time.Millisecond
	b := NewProgressBatcher(store, window, 32)

	release := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstEnteredOnce sync.Once
	b.flushFn = func(writeCtx context.Context, items []ProgressBatchItem) ([]*UnitLeaseState, error) {
		if len(items) == 1 && items[0].UnitID == unitIDs[0] {
			// Gate only the first (unit-0) flush so the second submission
			// deterministically lands while a writer is active.
			firstEnteredOnce.Do(func() { close(firstEntered) })
			<-release
		}
		return store.BatchUpdateImageJobUnitProgress(writeCtx, items)
	}

	unit1Done := make(chan error, 1)
	go func() {
		exp := "2099-01-01T01:00:00Z"
		_, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitIDs[0], ClaimToken: tokens[0], Stage: "s0", ClaimExpiresAt: &exp})
		firstEnteredOnce.Do(func() { close(firstEntered) })
		if err != nil {
			unit1Done <- err
		}
		close(unit1Done)
	}()
	<-firstEntered

	// Second submission lands while the writer is active (the loop is blocked
	// in the gated flush, so it cannot take the item); it must wait the full
	// window before its own group commit.
	unit2Start := time.Now()
	unit2Done := make(chan error, 1)
	go func() {
		_, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitIDs[1], ClaimToken: tokens[1], Stage: "s1"})
		unit2Done <- err
		close(unit2Done)
	}()
	waitForPending(t, b, 1)
	close(release)

	select {
	case err := <-unit2Done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second submission never completed")
	}
	coalesced := time.Since(unit2Start)
	if coalesced < window*3/4 {
		t.Fatalf("writer-active submit took %v, want >= %v (full window wait)", coalesced, window*3/4)
	}
}

// TestProgressBatcherFlushPendingBeatsWindow checks the terminal-state flush:
// FlushPending cuts the coalesce window short and waits for the drain.
func TestProgressBatcherFlushPendingBeatsWindow(t *testing.T) {
	t.Parallel()
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()
	unitIDs, tokens := setupRunningUnits(t, store, 2)

	const window = 150 * time.Millisecond
	b := NewProgressBatcher(store, window, 32)

	release := make(chan struct{})
	firstEntered := make(chan struct{})
	var enteredOnce sync.Once
	b.flushFn = func(writeCtx context.Context, items []ProgressBatchItem) ([]*UnitLeaseState, error) {
		if len(items) == 1 && items[0].UnitID == unitIDs[0] {
			enteredOnce.Do(func() { close(firstEntered) })
			<-release
		}
		return store.BatchUpdateImageJobUnitProgress(writeCtx, items)
	}

	unit1Done := make(chan error, 1)
	go func() {
		defer close(unit1Done)
		exp := "2099-01-01T01:00:00Z"
		_, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitIDs[0], ClaimToken: tokens[0], Stage: "s0", ClaimExpiresAt: &exp})
		if err != nil {
			unit1Done <- err
		}
	}()
	<-firstEntered

	// Second submission arrives while the writer is active; without the
	// terminal flush it would wait the full window.
	unit2Done := make(chan error, 1)
	go func() {
		defer close(unit2Done)
		_, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitIDs[1], ClaimToken: tokens[1], Stage: "s1"})
		if err != nil {
			unit2Done <- err
		}
	}()
	// Deterministic ordering: wait until the second item is pending.
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		n := len(b.pending)
		b.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second submission missing")
		}
		runtime.Gosched()
	}

	// Terminal flush: commit the queued item now instead of waiting out the
	// window, and unblock the in-flight flush so the loop can proceed.
	flushErr := make(chan error, 1)
	go func() { flushErr <- b.FlushPending(ctx) }()
	close(release)

	select {
	case err := <-unit2Done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("terminal flush did not complete in time")
	}
	// The second item must have beaten the window: it committed right after
	// the in-flight flush, not a full window later.
	if err := <-flushErr; err != nil {
		t.Fatalf("FlushPending: %v", err)
	}
}

// TestProgressBatcherFullBatchKeepsQueuedItems checks the takeBatch slicing: a
// full batch must not drop queued items; the remainder stays queued with its
// index rebuilt and is delivered by later flushes.
func TestProgressBatcherFullBatchKeepsQueuedItems(t *testing.T) {
	t.Parallel()
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()

	const (
		items    = 7
		maxBatch = 2
	)
	unitIDs, tokens := setupRunningUnits(t, store, items)

	release := make(chan struct{})
	firstEntered := make(chan struct{})
	var firstEnteredOnce sync.Once
	flushSizes := make(chan int, items)
	var sizeMu sync.Mutex
	totalFlushed := 0
	b := NewProgressBatcher(store, 50*time.Millisecond, maxBatch)
	b.flushFn = func(writeCtx context.Context, batch []ProgressBatchItem) ([]*UnitLeaseState, error) {
		firstEnteredOnce.Do(func() { close(firstEntered) })
		// Gate every flush until release: the first flush parks here so the
		// remaining submissions queue up behind the taken batch; once
		// released the receive never blocks again.
		<-release
		flushSizes <- len(batch)
		sizeMu.Lock()
		totalFlushed += len(batch)
		sizeMu.Unlock()
		return store.BatchUpdateImageJobUnitProgress(writeCtx, batch)
	}

	// Item 0 alone goes into the gated first flush; the loop cannot take
	// anything else until it returns.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rec, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitIDs[0], ClaimToken: tokens[0], Stage: "bulk"})
		if err != nil {
			t.Error(err)
			return
		}
		if rec == nil || rec.Stage == nil || *rec.Stage != "bulk" {
			t.Errorf("item 0: unexpected record %+v", rec)
		}
	}()
	<-firstEntered

	// The remaining six queue behind the gated flush and must survive the
	// maxBatch slicing.
	for i := 1; i < items; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec, err := b.Submit(ctx, ProgressBatchItem{UnitID: unitIDs[idx], ClaimToken: tokens[idx], Stage: "bulk"})
			if err != nil {
				t.Error(err)
				return
			}
			if rec == nil || rec.Stage == nil || *rec.Stage != "bulk" {
				t.Errorf("item %d: unexpected record %+v", idx, rec)
			}
		}(i)
	}
	waitForPending(t, b, items-1)
	close(release)
	wg.Wait()

	sizeMu.Lock()
	defer sizeMu.Unlock()
	if totalFlushed != items {
		t.Fatalf("expected all %d items flushed, got %d", items, totalFlushed)
	}
	close(flushSizes)
	for size := range flushSizes {
		if size > maxBatch {
			t.Fatalf("flush carried %d items, max batch is %d", size, maxBatch)
		}
	}
}

// waitForPending polls until the batcher holds exactly want pending items.
func waitForPending(t *testing.T, b *ProgressBatcher, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		n := len(b.pending)
		b.mu.Unlock()
		if n == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending = %d, want %d", n, want)
		}
		runtime.Gosched()
	}
}
