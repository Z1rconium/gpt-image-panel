package ssefeed

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
)

// DefaultPeerHeartbeatWindow is the heartbeat freshness window used to detect sibling backend instances.
const DefaultPeerHeartbeatWindow = 60 * time.Second

// InstanceTopology tracks whether this process is currently the sole active worker in SQLite.
// It defaults to false (multi-instance safe mode) until a coordination refresh confirms zero other active workers.
type InstanceTopology struct {
	selfWorkerID string
	peerWindow   time.Duration
	single       atomic.Bool

	mu        sync.Mutex
	nextID    int
	listeners map[int]func(bool)
}

// NewInstanceTopology creates an InstanceTopology tracker for selfWorkerID.
func NewInstanceTopology(selfWorkerID string, peerWindow time.Duration) *InstanceTopology {
	if peerWindow <= 0 {
		peerWindow = DefaultPeerHeartbeatWindow
	}
	return &InstanceTopology{
		selfWorkerID: selfWorkerID,
		peerWindow:   peerWindow,
		listeners:    make(map[int]func(bool)),
	}
}

// IsSingleInstance reports whether only this instance is currently active.
func (t *InstanceTopology) IsSingleInstance() bool {
	if t == nil {
		return false
	}
	return t.single.Load()
}

// UpdateOtherWorkers updates single-instance state from the count of other active workers and notifies listeners on transitions.
func (t *InstanceTopology) UpdateOtherWorkers(otherCount int) bool {
	if t == nil {
		return false
	}
	next := otherCount == 0
	prev := t.single.Swap(next)
	if prev != next {
		t.notify(next)
	}
	return next
}

// Refresh queries SQLite worker_heartbeats for active peer instances and updates topology state.
// On SQLite error it conservatively degrades to multi-instance mode (false).
func (t *InstanceTopology) Refresh(ctx context.Context, coord *coordination.Store, now time.Time) (bool, error) {
	if t == nil {
		return false, nil
	}
	if coord == nil {
		prev := t.single.Swap(false)
		if prev {
			t.notify(false)
		}
		return false, nil
	}
	otherCount, err := coord.CountOtherActiveWorkers(ctx, t.selfWorkerID, t.peerWindow, now)
	if err != nil {
		prev := t.single.Swap(false)
		if prev {
			t.notify(false)
		}
		return false, err
	}
	return t.UpdateOtherWorkers(otherCount), nil
}

// SubscribeChange registers a callback invoked whenever single-instance state changes.
func (t *InstanceTopology) SubscribeChange(fn func(bool)) (unsubscribe func()) {
	if t == nil || fn == nil {
		return func() {}
	}
	t.mu.Lock()
	t.nextID++
	id := t.nextID
	t.listeners[id] = fn
	t.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			delete(t.listeners, id)
			t.mu.Unlock()
		})
	}
}

func (t *InstanceTopology) notify(single bool) {
	t.mu.Lock()
	cbs := make([]func(bool), 0, len(t.listeners))
	for _, fn := range t.listeners {
		cbs = append(cbs, fn)
	}
	t.mu.Unlock()
	for _, fn := range cbs {
		fn(single)
	}
}
