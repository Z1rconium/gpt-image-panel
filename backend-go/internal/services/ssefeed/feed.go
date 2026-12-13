package ssefeed

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

const DefaultQueueMaxsize = 20

// Event represents an internal keyed SSE message (Missing=true closes subscriber streams).
//
// Publishers fill Payload/Digest/Version once (see KeyedFeed.Publish) so that every
// subscriber writes the same bytes without re-encoding Data; a zero Version means the
// event was not produced by a feed and subscribers must encode it themselves.
type Event struct {
	Event   string
	Data    any
	Missing bool
	// Payload is the JSON-encoded Data, produced once per publication.
	Payload []byte
	// Digest identifies Payload content for subscriber-side frame deduplication.
	Digest uint64
	// Version is the feed-wide publication sequence number.
	Version uint64
}

// KeyedFeed manages per-process keyed subscribers and a lazy cross-worker SQLite edge poller.
type KeyedFeed struct {
	name           string
	cfgStore       *config.Store
	metrics        *observability.MetricsStore
	logger         *slog.Logger
	pollMetricName string
	baseInterval   time.Duration
	baseIntervalFn func() time.Duration
	readEdges      func(ctx context.Context, keys []string) (map[string]string, error)
	readEvent      func(ctx context.Context, key string) (Event, error)

	mu            sync.Mutex
	subscribers   map[string]map[chan Event]struct{}
	topology      *InstanceTopology
	pollerRunning bool
	pollerWg      sync.WaitGroup
	version       atomic.Uint64

	// pollCtxFn supplies the context for the cross-worker edge poller.
	// Wired to the app's background-worker context so pollers stop during
	// container shutdown instead of outliving the DB they query.
	pollCtxFn func() context.Context
}

// SetTopology attaches an InstanceTopology tracker to switch between in-process bus and SQLite polling.
func (f *KeyedFeed) SetTopology(t *InstanceTopology) {
	f.mu.Lock()
	f.topology = t
	f.mu.Unlock()
}

func (f *KeyedFeed) isInProcessBusActive() bool {
	f.mu.Lock()
	t := f.topology
	f.mu.Unlock()
	if t == nil || !t.IsSingleInstance() {
		return false
	}
	if f.cfgStore != nil {
		if cfg := f.cfgStore.Load(); cfg != nil && !cfg.GoSSEInProcessBus {
			return false
		}
	}
	return true
}

// NewKeyedFeed creates a KeyedFeed.
func NewKeyedFeed(
	name string,
	cfgStore *config.Store,
	metrics *observability.MetricsStore,
	logger *slog.Logger,
	pollMetricName string,
	baseInterval time.Duration,
	readEdges func(ctx context.Context, keys []string) (map[string]string, error),
	readEvent func(ctx context.Context, key string) (Event, error),
	opts ...Option,
) *KeyedFeed {
	f := &KeyedFeed{
		name:           name,
		cfgStore:       cfgStore,
		metrics:        metrics,
		logger:         logger,
		pollMetricName: pollMetricName,
		baseInterval:   max(50*time.Millisecond, baseInterval),
		readEdges:      readEdges,
		readEvent:      readEvent,
		subscribers:    make(map[string]map[chan Event]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	return f
}

// Option customizes a KeyedFeed.
type Option func(*KeyedFeed)

// WithBaseIntervalFn overrides the poller base interval dynamically (re-read
// every poll round) so hot-reloaded interval settings apply without
// recreating the feed.
func WithBaseIntervalFn(fn func() time.Duration) Option {
	return func(f *KeyedFeed) {
		f.baseIntervalFn = fn
	}
}

// WithPollContext provides the parent context for the edge poller, replacing
// the default (the first subscriber's request context detached from
// cancellation). The function is evaluated when a poller starts.
func WithPollContext(fn func() context.Context) Option {
	return func(f *KeyedFeed) {
		f.pollCtxFn = fn
	}
}

// currentBaseInterval returns the effective poller base interval.
func (f *KeyedFeed) currentBaseInterval() time.Duration {
	if f.baseIntervalFn != nil {
		if d := f.baseIntervalFn(); d > 0 {
			return max(50*time.Millisecond, d)
		}
	}
	return f.baseInterval
}

func publishChan(ch chan Event, ev Event) {
	select {
	case ch <- ev:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- ev:
	default:
	}
}

// Subscribe registers a bounded subscriber channel for key and starts the edge poller if idle.
func (f *KeyedFeed) Subscribe(ctx context.Context, key string) (ch chan Event, unsubscribe func()) {
	ch = make(chan Event, DefaultQueueMaxsize)
	f.mu.Lock()
	set, ok := f.subscribers[key]
	if !ok {
		set = make(map[chan Event]struct{})
		f.subscribers[key] = set
	}
	set[ch] = struct{}{}
	needPoller := !f.pollerRunning
	if needPoller {
		f.pollerRunning = true
		f.pollerWg.Add(1)
	}
	f.mu.Unlock()

	if needPoller {
		// Poller self-terminates once subscribers empty or ctx cancels.
		// Prefer the app-managed poll context (tied to shutdown) over the
		// first subscriber's request context, which says nothing about the
		// process lifetime.
		pollCtx := context.WithoutCancel(ctx)
		if f.pollCtxFn != nil {
			if base := f.pollCtxFn(); base != nil {
				pollCtx = base
			}
		}
		go f.runPoller(pollCtx)
	}

	var once sync.Once
	unsubscribe = func() {
		once.Do(func() {
			f.mu.Lock()
			if set, ok := f.subscribers[key]; ok {
				delete(set, ch)
				if len(set) == 0 {
					delete(f.subscribers, key)
				}
			}
			f.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

// Wait stops cleanly only after any active background poller exits.
func (f *KeyedFeed) Wait() {
	f.pollerWg.Wait()
}

// Prepare encodes ev once for all subscribers: payload, content digest and sequence version.
func (f *KeyedFeed) Prepare(ev Event) Event {
	if ev.Missing {
		return ev
	}
	if ev.Version == 0 {
		ev.Version = f.version.Add(1)
	}
	if ev.Payload == nil && ev.Data != nil {
		if payload, err := EncodeEventPayload(ev.Data); err == nil {
			ev.Payload = payload
		}
	}
	if ev.Payload != nil && ev.Digest == 0 {
		ev.Digest = PayloadDigest(ev.Payload)
	}
	return ev
}

// Publish pushes an event immediately to all in-process subscribers of key.
func (f *KeyedFeed) Publish(key string, ev Event) {
	if f.metrics != nil {
		f.metrics.Increment("sse.inprocess_bus.published", 1)
	}
	ev = f.Prepare(ev)
	// Fan-out targets are snapshotted under the lock; keep the common
	// subscriber counts on the stack instead of allocating per event.
	var inline [8]chan Event
	targets := inline[:0]
	f.mu.Lock()
	set := f.subscribers[key]
	for ch := range set {
		targets = append(targets, ch)
	}
	f.mu.Unlock()
	for _, ch := range targets {
		publishChan(ch, ev)
	}
}

func (f *KeyedFeed) snapshotSubscribers() map[string][]chan Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap := make(map[string][]chan Event, len(f.subscribers))
	for k, set := range f.subscribers {
		if len(set) == 0 {
			continue
		}
		list := make([]chan Event, 0, len(set))
		for ch := range set {
			list = append(list, ch)
		}
		snap[k] = list
	}
	return snap
}

func (f *KeyedFeed) runPoller(ctx context.Context) {
	defer func() {
		f.mu.Lock()
		f.pollerRunning = false
		f.mu.Unlock()
		f.pollerWg.Done()
	}()

	lastEdges := make(map[string]string)
	delay := f.currentBaseInterval().Seconds()

	f.mu.Lock()
	topo := f.topology
	f.mu.Unlock()
	topoWake := make(chan struct{}, 1)
	if topo != nil {
		unsubTopo := topo.SubscribeChange(func(bool) {
			select {
			case topoWake <- struct{}{}:
			default:
			}
		})
		defer unsubTopo()
	}

	timer := time.NewTimer(f.currentBaseInterval())
	defer timer.Stop()
	resetTimer := func(d time.Duration) {
		timer.Stop()
		select {
		case <-timer.C:
		default:
		}
		timer.Reset(max(d, time.Millisecond))
	}

	for {
		snap := f.snapshotSubscribers()
		if len(snap) == 0 {
			return
		}
		if f.isInProcessBusActive() {
			// Single-instance in-process bus active: zero SQLite edge polling while staying ready to resume if a peer joins.
			clear(lastEdges)
			resetTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				return
			case <-topoWake:
			case <-timer.C:
			}
			continue
		}

		keys := make([]string, 0, len(snap))
		for k := range snap {
			keys = append(keys, k)
		}
		edges, err := f.readEdges(ctx, keys)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if f.logger != nil {
				f.logger.Warn("SSE poller edge query error; backing off and retrying",
					slog.String("feed", f.name), slog.String("error", err.Error()))
			}
			// A transient read error (SQLITE_BUSY, a checkpoint, ...) must
			// not kill the poller: already-subscribed connections would
			// silently stop receiving cross-instance events until some new
			// Subscribe happened to restart it. Back off and keep polling;
			// the poller still exits on ctx cancellation or when all
			// subscribers are gone.
			maxBackoff := 2.0
			if cfg := f.cfgStore.Load(); cfg != nil && cfg.SSEIdleBackoffMaxSeconds > 0 {
				maxBackoff = cfg.SSEIdleBackoffMaxSeconds
			}
			delay = NextPollDelay(f.currentBaseInterval().Seconds(), delay, false, maxBackoff)
			resetTimer(time.Duration(delay * float64(time.Second)))
			select {
			case <-ctx.Done():
				return
			case <-topoWake:
			case <-timer.C:
			}
			continue
		}
		if f.metrics != nil && f.pollMetricName != "" {
			f.metrics.Increment(f.pollMetricName, 1)
		}

		changed := false
		for _, k := range keys {
			if _, ok := edges[k]; !ok {
				for _, ch := range snap[k] {
					publishChan(ch, Event{Missing: true})
				}
				delete(lastEdges, k)
				changed = true
			}
		}
		for k, edgeVal := range edges {
			if prev, seen := lastEdges[k]; !seen || prev != edgeVal {
				ev, err := f.readEvent(ctx, k)
				if err == nil {
					ev = f.Prepare(ev)
					for _, ch := range snap[k] {
						publishChan(ch, ev)
					}
					changed = true
				}
			}
		}
		// Reuse the edge map instead of rebuilding it every round.
		clear(lastEdges)
		for k, v := range edges {
			lastEdges[k] = v
		}

		maxBackoff := 2.0
		if cfg := f.cfgStore.Load(); cfg != nil && cfg.SSEIdleBackoffMaxSeconds > 0 {
			maxBackoff = cfg.SSEIdleBackoffMaxSeconds
		}
		baseSec := f.currentBaseInterval().Seconds()
		delay = NextPollDelay(baseSec, delay, changed, maxBackoff)
		if delay > baseSec && f.metrics != nil {
			f.metrics.Increment("sse.poll_idle_backoff", 1)
		}

		resetTimer(time.Duration(delay * float64(time.Second)))
		select {
		case <-ctx.Done():
			return
		case <-topoWake:
		case <-timer.C:
		}
	}
}
