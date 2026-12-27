package httpx

import (
	"context"
	"fmt"
	"sync"
)

// MemoryBudget coordinates bounded in-flight upstream download memory across
// tasks (P1-5): borrows are counted against an adjustable capacity, in-flight
// borrows are never preempted, and a lowered capacity pauses new admissions
// until in-flight usage drains. Waiters are granted in FIFO order, so one
// oversized request cannot starve smaller ones queued behind it.
type MemoryBudget struct {
	mu         sync.Mutex
	limitBytes int64
	usedBytes  int64
	queue      []*budgetWaiter
}

// budgetWaiter is one FIFO entry waiting for capacity.
type budgetWaiter struct {
	need int64
	done chan error
}

// NewMemoryBudget creates a budget capped at max(limitBytes, 1).
func NewMemoryBudget(limitBytes int64) *MemoryBudget {
	if limitBytes <= 0 {
		limitBytes = 1
	}
	return &MemoryBudget{limitBytes: limitBytes}
}

// Limit returns the current capacity in bytes.
func (b *MemoryBudget) Limit() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.limitBytes
}

// InFlight returns the borrowed byte total outstanding right now.
func (b *MemoryBudget) InFlight() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usedBytes
}

// Queued returns how many reservations currently wait for capacity. Admission
// dashboards use it to size the budget against real contention.
func (b *MemoryBudget) Queued() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.queue)
}

// AdjustCapacity moves the capacity to limitBytes. In-flight borrows keep
// their weight; a lowered capacity only pauses new admissions until in-flight
// usage drains, so no borrow is ever preempted. Waiters re-evaluate on the
// next release.
func (b *MemoryBudget) AdjustCapacity(limitBytes int64) {
	if b == nil || limitBytes <= 0 {
		return
	}
	b.mu.Lock()
	b.limitBytes = limitBytes
	b.mu.Unlock()
}

// Reserve waits until bytes fit in the memory budget and returns a release
// closure. It rejects immediately when the request exceeds the whole budget;
// otherwise it queues FIFO until in-flight usage leaves room (P1-5).
func (b *MemoryBudget) Reserve(ctx context.Context, bytes int64) (func(), error) {
	if b == nil || bytes <= 0 {
		return func() {}, nil
	}
	b.mu.Lock()
	if bytes > b.limitBytes {
		b.mu.Unlock()
		return nil, fmt.Errorf("requested %d bytes exceeds upstream memory budget of %d bytes", bytes, b.limitBytes)
	}
	// Fast path: nobody waits and capacity is free, so take it without
	// registering a waiter.
	if len(b.queue) == 0 && b.usedBytes+bytes <= b.limitBytes {
		b.usedBytes += bytes
		b.mu.Unlock()
		var once sync.Once
		return func() { once.Do(func() { b.release(bytes) }) }, nil
	}
	w := &budgetWaiter{need: bytes, done: make(chan error, 1)}
	b.queue = append(b.queue, w)
	b.mu.Unlock()

	select {
	case <-w.done:
		var once sync.Once
		return func() { once.Do(func() { b.release(w.need) }) }, nil
	case <-ctx.Done():
		b.mu.Lock()
		stillQueued := false
		for i, q := range b.queue {
			if q == w {
				b.queue = append(b.queue[:i], b.queue[i+1:]...)
				stillQueued = true
				break
			}
		}
		if !stillQueued {
			// pumpLocked already removed and accounted this waiter. Cancellation
			// wins the select instead of consuming that grant, so return its need
			// and give the next waiter the capacity before returning the error.
			b.usedBytes -= w.need
			b.pumpLocked()
		}
		b.mu.Unlock()
		return nil, ctx.Err()
	}
}

// TryReserve acquires bytes without waiting. It fails when the request is
// oversized, capacity is insufficient, or older waiters already hold the FIFO
// queue. Callers holding another reservation use this to avoid nested-wait
// starvation; the boolean is false when no capacity was acquired.
func (b *MemoryBudget) TryReserve(bytes int64) (func(), bool) {
	if b == nil || bytes <= 0 {
		return func() {}, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if bytes > b.limitBytes || len(b.queue) > 0 || b.usedBytes+bytes > b.limitBytes {
		return nil, false
	}
	b.usedBytes += bytes
	var once sync.Once
	return func() { once.Do(func() { b.release(bytes) }) }, true
}

// release returns borrowed weight and re-evaluates queued waiters.
func (b *MemoryBudget) release(bytes int64) {
	b.mu.Lock()
	b.usedBytes -= bytes
	b.pumpLocked()
	b.mu.Unlock()
}

// pumpLocked grants queued waiters in FIFO order while they fit. Callers hold
// b.mu.
func (b *MemoryBudget) pumpLocked() {
	for len(b.queue) > 0 {
		w := b.queue[0]
		if b.usedBytes+w.need > b.limitBytes {
			// The FIFO head does not fit yet: stop scanning so smaller
			// requests behind it cannot cut in front.
			return
		}
		b.queue = b.queue[1:]
		b.usedBytes += w.need
		w.done <- nil
	}
}
