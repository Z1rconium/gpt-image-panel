package imagejobs

import (
	"context"
	"sync"
	"time"
)

const (
	defaultProgressBatchWindow = 2 * time.Millisecond
	defaultProgressMaxBatch    = 32
)

type progressResult struct {
	rec *UnitLeaseState
	err error
}

type progressReq struct {
	item    ProgressBatchItem
	waiters []chan progressResult
}

// ProgressBatcher coalesces concurrent image_job_units progress writes into single SQLite transactions.
type ProgressBatcher struct {
	store    *Store
	window   time.Duration
	maxBatch int

	mu      sync.Mutex
	pending []*progressReq
	index   map[string]int
	running bool
	wakeCh  chan struct{}
}

// NewProgressBatcher constructs a ProgressBatcher bound to store.
func NewProgressBatcher(store *Store, window time.Duration, maxBatch int) *ProgressBatcher {
	if window <= 0 {
		window = defaultProgressBatchWindow
	}
	if maxBatch <= 0 {
		maxBatch = defaultProgressMaxBatch
	}
	return &ProgressBatcher{
		store:    store,
		window:   window,
		maxBatch: maxBatch,
		index:    make(map[string]int),
		wakeCh:   make(chan struct{}, 1),
	}
}

// Submit enqueues a progress update and waits for its group-committed result.
func (b *ProgressBatcher) Submit(ctx context.Context, item ProgressBatchItem) (*UnitLeaseState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resCh := make(chan progressResult, 1)

	b.mu.Lock()
	if idx, exists := b.index[item.UnitID]; exists {
		req := b.pending[idx]
		req.item = item
		req.waiters = append(req.waiters, resCh)
	} else {
		b.index[item.UnitID] = len(b.pending)
		b.pending = append(b.pending, &progressReq{
			item:    item,
			waiters: []chan progressResult{resCh},
		})
	}
	full := len(b.pending) >= b.maxBatch
	if !b.running {
		b.running = true
		go b.runLoop()
	}
	b.mu.Unlock()

	if full {
		select {
		case b.wakeCh <- struct{}{}:
		default:
		}
	}

	select {
	case res := <-resCh:
		return res.rec, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *ProgressBatcher) runLoop() {
	timer := time.NewTimer(b.window)
	defer timer.Stop()
	for {
		b.mu.Lock()
		n := len(b.pending)
		if n == 0 {
			b.running = false
			b.mu.Unlock()
			return
		}
		needWait := n < b.maxBatch
		b.mu.Unlock()

		if needWait {
			timer.Reset(b.window)
			select {
			case <-timer.C:
			case <-b.wakeCh:
				if !timer.Stop() {
					// Drain a concurrent expiry: without this, the stale tick
					// left in the channel could make the next Reset fire
					// immediately and collapse the group-commit window.
					select {
					case <-timer.C:
					default:
					}
				}
			}
		}

		b.mu.Lock()
		if len(b.pending) == 0 {
			b.running = false
			b.mu.Unlock()
			return
		}
		batch := b.pending
		b.pending = nil
		clear(b.index)
		b.mu.Unlock()

		items := make([]ProgressBatchItem, len(batch))
		for i, req := range batch {
			items[i] = req.item
		}

		writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		recs, err := b.store.BatchUpdateImageJobUnitProgress(writeCtx, items)
		cancel()

		b.store.incMetric("sqlite.progress_batch.flushes", 1)
		b.store.incMetric("sqlite.progress_batch.items", int64(len(items)))

		for i, req := range batch {
			var rec *UnitLeaseState
			if err == nil && i < len(recs) {
				rec = recs[i]
			}
			res := progressResult{rec: rec, err: err}
			for _, ch := range req.waiters {
				ch <- res
			}
		}
	}
}
