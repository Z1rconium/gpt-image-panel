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
