package httpx

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestMemoryBudgetAdjustCapacityShrinkPausesAdmissions (P1-5): in-flight
// borrows keep their weight, a lowered capacity pauses new admissions until
// in-flight usage drains, and once it does the new capacity applies.
func TestMemoryBudgetAdjustCapacityShrinkPausesAdmissions(t *testing.T) {
	b := NewMemoryBudget(100)

	rel, err := b.Reserve(context.Background(), 80)
	if err != nil {
		t.Fatalf("reserve 80: %v", err)
	}

	// Shrink below the in-flight usage: the borrow survives untouched.
	b.AdjustCapacity(50)
	if got := b.InFlight(); got != 80 {
		t.Fatalf("in-flight after shrink = %d, want 80 (borrows are never preempted)", got)
	}

	// New admissions pause: a request that cannot fit waits.
	pauseCtx, cancelPause := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelPause()
	if _, err := b.Reserve(pauseCtx, 30); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shrunken budget admitted a request beyond capacity: err=%v", err)
	}

	// A request that could never fit the new capacity is rejected up front.
	if _, err := b.Reserve(context.Background(), 60); err == nil {
		t.Fatal("expected rejection for a request larger than the new capacity")
	}

	// Draining the in-flight borrow converges the budget to the new capacity.
	rel()
	rel2, err := b.Reserve(context.Background(), 45)
	if err != nil {
		t.Fatalf("reserve 45 under new capacity: %v", err)
	}
	if got := b.Limit(); got != 50 {
		t.Fatalf("limit = %d, want 50", got)
	}
	rel2()

	// Growing the capacity admits again.
	b.AdjustCapacity(200)
	rel3, err := b.Reserve(context.Background(), 150)
	if err != nil {
		t.Fatalf("reserve 150 after grow: %v", err)
	}
	rel3()
}

// TestMemoryBudgetFIFOGrantOrder: the queued head is granted first and a later
// waiter cannot jump ahead of it, even when capacity for both would allow it.
func TestMemoryBudgetFIFOGrantOrder(t *testing.T) {
	b := NewMemoryBudget(100)
	rel, err := b.Reserve(context.Background(), 100)
	if err != nil {
		t.Fatalf("reserve full capacity: %v", err)
	}

	// Two waiters each need 60 of the 100-byte budget: after one release only
	// the FIFO head can be granted, proving the queue order is respected.
	var wg sync.WaitGroup
	wg.Add(2)
	starts := []chan struct{}{make(chan struct{}), make(chan struct{})}
	grants := make(chan int, 2)
	releases := []chan struct{}{make(chan struct{}), make(chan struct{})}
	for i := range starts {
		go func(idx int, gate, release chan struct{}) {
			defer wg.Done()
			<-gate
			relN, err := b.Reserve(context.Background(), 60)
			if err != nil {
				t.Errorf("waiter %d reserve: %v", idx, err)
				return
			}
			grants <- idx
			<-release
			relN()
		}(i, starts[i], releases[i])
	}
	waitQueued := func(want int, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for b.Queued() < want {
			if time.Now().After(deadline) {
				t.Fatalf("%s never queued", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	close(starts[0])
	waitQueued(1, "waiter 0")
	close(starts[1])
	waitQueued(2, "waiter 1")

	rel() // frees the whole capacity: grants only the FIFO head
	if first := <-grants; first != 0 {
		t.Fatalf("first grant went to waiter %d, want 0", first)
	}
	if b.Queued() != 1 {
		t.Fatalf("queued %d after the first grant, want 1 (the tail waits behind the head)", b.Queued())
	}
	close(releases[0]) // head releases: the tail is granted next
	if second := <-grants; second != 1 {
		t.Fatalf("second grant went to waiter %d, want 1", second)
	}
	close(releases[1])
	wg.Wait()
}

// TestMemoryBudgetReserveContextCancel: a cancelled waiter leaves the queue
// without holding capacity.
func TestMemoryBudgetReserveContextCancel(t *testing.T) {
	b := NewMemoryBudget(100)
	rel, err := b.Reserve(context.Background(), 100)
	if err != nil {
		t.Fatalf("reserve full capacity: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Reserve(ctx, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err=%v", err)
	}
	rel()

	// Capacity is fully available again.
	rel2, err := b.Reserve(context.Background(), 100)
	if err != nil {
		t.Fatalf("reserve after cancel: %v", err)
	}
	rel2()
}

// TestMemoryBudgetReserveCancelAfterGrantReleasesCapacity regresses the race
// where cancellation wins after pumpLocked has removed and accounted a waiter.
// The grant notification is withheld to make that select choice deterministic.
func TestMemoryBudgetReserveCancelAfterGrantReleasesCapacity(t *testing.T) {
	b := NewMemoryBudget(100)
	// The test releases this initial reservation directly while holding b.mu
	// below, so its release closure is intentionally discarded.
	if _, err := b.Reserve(context.Background(), 100); err != nil {
		t.Fatalf("reserve full capacity: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelResult := make(chan error, 1)
	go func() {
		_, err := b.Reserve(ctx, 60)
		cancelResult <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for b.Queued() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("waiter never queued")
		}
		time.Sleep(time.Millisecond)
	}

	b.mu.Lock()
	granted := b.queue[0]
	next := &budgetWaiter{need: 60, done: make(chan error, 1)}
	b.queue = append(b.queue, next)

	// Release the initial 100 and reproduce pumpLocked's post-grant state for
	// granted: it is no longer queued and its 60 bytes are accounted. Keeping
	// granted.done unsignaled forces Reserve down the cancellation arm.
	b.usedBytes -= 100
	b.queue = b.queue[1:]
	b.usedBytes += granted.need
	b.mu.Unlock()

	cancel()
	select {
	case err := <-cancelResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled granted waiter err=%v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled granted waiter did not return")
	}

	// Cancellation must repay the granted 60 bytes and pump the FIFO successor
	// before Reserve returns. The send happens before cancelResult is sent, so
	// this non-blocking receive is deterministic.
	select {
	case err := <-next.done:
		if err != nil {
			t.Fatalf("next waiter grant err=%v", err)
		}
	default:
		t.Fatalf("cancellation did not pump the next waiter: in-flight=%d queued=%d", b.InFlight(), b.Queued())
	}
	if got := b.InFlight(); got != 60 {
		t.Fatalf("in-flight after successor grant = %d, want 60", got)
	}

	b.release(next.need)
	if got := b.InFlight(); got != 0 {
		t.Fatalf("in-flight after all releases = %d, want 0", got)
	}

	// A full-capacity reservation proves the cancelled grant left no leaked
	// accounting behind.
	full, err := b.Reserve(context.Background(), 100)
	if err != nil {
		t.Fatalf("reserve full capacity after cancellation: %v", err)
	}
	full()
	if got := b.InFlight(); got != 0 {
		t.Fatalf("in-flight after full-capacity release = %d, want 0", got)
	}
}

// TestMemoryBudgetAdjustCapacityConcurrent hammers Reserve/Release and
// AdjustCapacity concurrently; -race verifies there is no data race and the
// accounting never exceeds the live capacity by more than one in-flight borrow.
func TestMemoryBudgetAdjustCapacityConcurrent(t *testing.T) {
	b := NewMemoryBudget(1000)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Adjuster goroutine: flip the capacity while borrows are in flight.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			b.AdjustCapacity(int64(500 + (i%5)*200))
			select {
			case <-stop:
				return
			default:
			}
		}
	}()

	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				rel, err := b.Reserve(context.Background(), 100)
				if err != nil {
					t.Errorf("reserve: %v", err)
					return
				}
				if inflight := b.InFlight(); inflight > 1300 {
					t.Errorf("in-flight %d exceeded the highest capacity ever set (1300)", inflight)
					rel()
					return
				}
				rel()
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		close(stop)
		t.Fatal("concurrent budget churn deadlocked")
	}
	if b.InFlight() != 0 {
		t.Fatalf("in-flight %d after all releases, want 0", b.InFlight())
	}
}

// TestMemoryBudgetOverCapacityRejectionPreserved keeps the documented
// over-capacity rejection semantics of the admission path.
func TestMemoryBudgetOverCapacityRejectionPreserved(t *testing.T) {
	b := NewMemoryBudget(100)
	_, err := b.Reserve(context.Background(), 101)
	if err == nil {
		t.Fatal("expected rejection for 101 bytes against a 100-byte budget")
	}
	want := fmt.Sprintf("requested %d bytes exceeds upstream memory budget of %d bytes", 101, 100)
	if err.Error() != want {
		t.Fatalf("error message changed: %q", err.Error())
	}
}

func TestMemoryBudgetTryReserveDoesNotWaitOrDisturbWaiters(t *testing.T) {
	b := NewMemoryBudget(200)
	releaseA, err := b.Reserve(context.Background(), 150)
	if err != nil {
		t.Fatal(err)
	}
	releaseB, err := b.Reserve(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if release, ok := b.TryReserve(25); ok {
		release()
		t.Fatal("try-reserve succeeded without capacity")
	}
	if got := b.InFlight(); got != 200 {
		t.Fatalf("failed try-reserve changed usage to %d", got)
	}
	releaseA()
	releaseDecode, ok := b.TryReserve(25)
	if !ok {
		t.Fatal("try-reserve failed after capacity was released")
	}
	if got := b.InFlight(); got != 75 {
		t.Fatalf("usage after decode reservation=%d, want 75", got)
	}
	releaseDecode()
	releaseB()
	if got := b.InFlight(); got != 0 {
		t.Fatalf("final usage=%d, want 0", got)
	}

	releaseHeld, err := b.Reserve(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	type reserveResult struct {
		release func()
		err     error
	}
	waited := make(chan reserveResult, 1)
	go func() {
		release, err := b.Reserve(context.Background(), 150)
		waited <- reserveResult{release: release, err: err}
	}()
	for b.Queued() == 0 {
		time.Sleep(time.Millisecond)
	}
	if release, ok := b.TryReserve(1); ok {
		release()
		t.Fatal("try-reserve bypassed an older FIFO waiter")
	}
	releaseHeld()
	result := <-waited
	if result.err != nil {
		t.Fatalf("queued reserve failed: %v", result.err)
	}
	result.release()
	if got := b.InFlight(); got != 0 {
		t.Fatalf("usage after FIFO waiter completed=%d, want 0", got)
	}
}
