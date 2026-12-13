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

// progressKey fences batched updates per claim: two leases of the same unit
// must never share a SQL statement or a result slot (P0-3), or a stale owner
// would receive the current owner's success and misread its lease as alive.
type progressKey struct {
	UnitID     string
	ClaimToken string
}

type progressReq struct {
	item    ProgressBatchItem
	waiters []chan progressResult
}

// ProgressBatcher coalesces concurrent image_job_units progress writes into single SQLite transactions.
//
// The commit window is adaptive: a loop that has not flushed yet (idle
// batcher) waits only a short grace — one eighth of the window — so a lone
// progress write pays a fraction of the window while same-tick arrivals of a
// burst still merge; once a flush has run, arrivals on top of it coalesce for
// the full window cap before the next group commit. A terminal-state flush
// (FlushPending) cuts the wait short entirely.
type ProgressBatcher struct {
	store    *Store
	window   time.Duration
	maxBatch int

	mu      sync.Mutex
	pending []*progressReq
	index   map[progressKey]int
	running bool
	wakeCh  chan struct{}

	// flushNow marks the next batch as immediate even while coalescing;
	// drainWaiters are closed once the pending set is empty.
	flushNow     bool
	drainWaiters []chan struct{}

	// flushFn is the write the loop uses; NewProgressBatcher binds it to
	// store.BatchUpdateImageJobUnitProgress. It is a field so tests can make
	// a flush slow or observe batching deterministically.
	flushFn func(ctx context.Context, items []ProgressBatchItem) ([]*UnitLeaseState, error)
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
		index:    make(map[progressKey]int),
		wakeCh:   make(chan struct{}, 1),
		flushFn:  store.BatchUpdateImageJobUnitProgress,
	}
}

// mergeClaimExpiry keeps the later of two valid claim expiries so a merged
// update never shortens a lease extension that is still pending in the batch.
func mergeClaimExpiry(oldVal, newVal *string) *string {
	if oldVal == nil {
		return newVal
	}
	if newVal == nil {
		return oldVal
	}
	if *newVal > *oldVal {
		return newVal
	}
	return oldVal
}

// Submit enqueues a progress update and waits for its group-committed result.
func (b *ProgressBatcher) Submit(ctx context.Context, item ProgressBatchItem) (*UnitLeaseState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resCh := make(chan progressResult, 1)

	b.mu.Lock()
	key := progressKey{UnitID: item.UnitID, ClaimToken: item.ClaimToken}
	if idx, exists := b.index[key]; exists {
		req := b.pending[idx]
		// Same claim token: only the latest progress is written, but a pending
		// lease extension must survive a later extension-free update.
		item.ClaimExpiresAt = mergeClaimExpiry(req.item.ClaimExpiresAt, item.ClaimExpiresAt)
		req.item = item
		req.waiters = append(req.waiters, resCh)
	} else {
		b.index[key] = len(b.pending)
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

	// An early ctx return leaves the fenced item queued; the SQL claim_token
	// filter still prevents a request that lost ownership from renewing, and
	// the buffered result channel keeps the flush from blocking.
	select {
	case res := <-resCh:
		return res.rec, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// FlushPending commits everything currently queued immediately and waits until
// the batcher is drained. Terminal-state callers use it so their last progress
// write never waits out the coalesce window. It reports ctx errors only; flush
// failures are delivered to the individual submitters as before.
func (b *ProgressBatcher) FlushPending(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	if len(b.pending) == 0 {
		b.mu.Unlock()
		return nil
	}
	b.flushNow = true
	drained := make(chan struct{})
	b.drainWaiters = append(b.drainWaiters, drained)
	b.mu.Unlock()

	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *ProgressBatcher) runLoop() {
	writerActive := false
	for {
		b.mu.Lock()
		if len(b.pending) == 0 {
			b.running = false
			b.flushNow = false
			waiters := b.drainWaiters
			b.drainWaiters = nil
			b.mu.Unlock()
			for _, ch := range waiters {
				close(ch)
			}
			return
		}
		// Adaptive window: a loop that has not flushed yet (idle batcher)
		// waits only a short grace — one eighth of the window — so a lone
		// progress write commits without the full window latency while the
		// stragglers of a burst still merge; once a flush has run, arrivals
		// on top of it wait the full window so they merge into the next
		// transaction. A full batch or a terminal flush cuts it short.
		needWait := len(b.pending) < b.maxBatch
		wait := b.window
		if !writerActive {
			wait = b.window / 8
		}
		if b.flushNow {
			b.flushNow = false
			needWait = false
		}
		b.mu.Unlock()

		if needWait {
			b.store.incMetric("sqlite.progress_batch.window_waits", 1)
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-b.wakeCh:
				// A full batch or an explicit flush cut the window short.
			}
			timer.Stop()
		}
		writerActive = true

		b.mu.Lock()
		if len(b.pending) == 0 {
			continue
		}
		// Take at most maxBatch entries per flush; anything left over stays
		// queued and its index is rebuilt for the next window, so a full
		// batch never drops queued items.
		take := min(len(b.pending), b.maxBatch)
		batch := b.pending[:take]
		rest := b.pending[take:]
		b.pending = nil
		clear(b.index)
		for i, req := range rest {
			b.index[progressKey{UnitID: req.item.UnitID, ClaimToken: req.item.ClaimToken}] = i
		}
		if len(rest) > 0 {
			b.pending = rest
		}
		b.mu.Unlock()

		items := make([]ProgressBatchItem, len(batch))
		for i, req := range batch {
			items[i] = req.item
		}

		writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		recs, err := b.flushFn(writeCtx, items)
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
