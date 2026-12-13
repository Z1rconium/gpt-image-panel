package ssefeed

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
)

const DefaultQueueMaxsize = 20

// detailReadChunkSize bounds one batched detail read so a very wide round
// cannot monopolize the poller and one failing chunk does not stall keys in
// the next chunk (the store layer chunks its SQL IN clauses internally too).
const detailReadChunkSize = 128

// keyRetryJitter widens the per-key detail-read retry backoff by ±20% so keys
// failing in the same round do not retry in lockstep.
const keyRetryJitter = 0.2

// keyPollState is poller-local per-key state. processed only advances after
// the detail read, encode and publish for that edge version all succeeded; a
// failed detail read keeps the previous value and schedules a bounded, jittered
// retry while the remaining keys continue.
type keyPollState struct {
	processed string    // edge version of the last fully published round
	failures  int       // consecutive detail-read failures for the pending version
	notBefore time.Time // earliest next retry after a failure (zero = due now)
}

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
	// readEvents optionally batch-reads details for changed keys; nil falls
	// back to one readEvent call per key.
	readEvents func(ctx context.Context, keys []string) (map[string]Event, error)

	// keyRetryBase/keyRetryMax override the per-key detail-read retry backoff
	// (tests); zero values fall back to the poll interval and the configured
	// idle backoff maximum.
	keyRetryBase time.Duration
	keyRetryMax  time.Duration

	// pollerExitHook is a test-only barrier invoked with f.mu held inside the
	// poller's final exit critical section, forcing last-unsubscribe vs
	// new-subscribe interleaves; it must not call f methods itself.
	pollerExitHook func()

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

// WithBatchReadEvents enables the batched detail-read path: when several
// subscribed keys changed in the same poll round their details are fetched in
// one call per chunk instead of one call per key. Implementations return one
// entry per fetched key; a key absent from the result (or carrying Missing)
// publishes the Missing close frame, matching readEvent semantics. Store
// implementations chunk large key sets internally (e.g. GetGenerateJobsByIDs).
func WithBatchReadEvents(fn func(ctx context.Context, keys []string) (map[string]Event, error)) Option {
	return func(f *KeyedFeed) {
		if fn != nil {
			f.readEvents = fn
		}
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
	// P2-2: snapshot the fan-out targets before encoding. A publish with no
	// subscribers used to run Prepare first, spending a full JSON encode
	// (~1.85ms and a 1MiB allocation for a preview frame) that nobody read.
	var inline [8]chan Event
	targets := inline[:0]
	f.mu.Lock()
	set := f.subscribers[key]
	for ch := range set {
		targets = append(targets, ch)
	}
	f.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	ev = f.Prepare(ev)
	for _, ch := range targets {
		publishChan(ch, ev)
	}
	// Published stays the attempt counter; delivered counts frames that
	// actually reached at least one subscriber channel.
	if f.metrics != nil {
		f.metrics.Increment("sse.inprocess_bus.delivered", int64(len(targets)))
	}
}

// nextKeyRetryDelay computes the bounded, jittered backoff before the next
// detail-read attempt after `failures` consecutive failures: the poll base
// interval doubling per failure, capped at the configured idle backoff max.
func (f *KeyedFeed) nextKeyRetryDelay(failures int) time.Duration {
	base := f.currentBaseInterval()
	if f.keyRetryBase > 0 {
		base = f.keyRetryBase
	}
	maxDelay := 2 * time.Second
	if f.cfgStore != nil {
		if cfg := f.cfgStore.Load(); cfg != nil && cfg.SSEIdleBackoffMaxSeconds > 0 {
			maxDelay = time.Duration(cfg.SSEIdleBackoffMaxSeconds * float64(time.Second))
		}
	}
	if f.keyRetryMax > 0 {
		maxDelay = f.keyRetryMax
	}
	delay := base
	for i := 1; i < failures && delay < maxDelay; i++ {
		delay = min(delay*2, maxDelay)
	}
	jittered := float64(delay) * (1.0 + (rand.Float64()*2-1)*keyRetryJitter)
	return max(time.Millisecond, time.Duration(jittered))
}

// readDetails reads, encodes and publishes the detail events for one chunk of
// changed keys, returning per-key success. Absent entries and Missing results
// publish the Missing close frame and count as published, matching the
// single-key readEvent path. A whole-chunk read error is returned for the
// caller's per-key retry bookkeeping.
func (f *KeyedFeed) readDetails(
	ctx context.Context,
	snap map[string][]chan Event,
	keys []string,
) (map[string]bool, error) {
	published := make(map[string]bool, len(keys))
	if f.readEvents != nil {
		events, err := f.readEvents(ctx, keys)
		if err != nil {
			return published, err
		}
		for _, k := range keys {
			ev, ok := events[k]
			if !ok || ev.Missing {
				for _, ch := range snap[k] {
					publishChan(ch, Event{Missing: true})
				}
				published[k] = true
				continue
			}
			ev = f.Prepare(ev)
			for _, ch := range snap[k] {
				publishChan(ch, ev)
			}
			published[k] = true
		}
		return published, nil
	}
	for _, k := range keys {
		if ctx.Err() != nil {
			return published, nil
		}
		ev, err := f.readEvent(ctx, k)
		if err != nil {
			continue
		}
		if ev.Missing {
			for _, ch := range snap[k] {
				publishChan(ch, Event{Missing: true})
			}
			published[k] = true
			continue
		}
		ev = f.Prepare(ev)
		for _, ch := range snap[k] {
			publishChan(ch, ev)
		}
		published[k] = true
	}
	return published, nil
}

// publishEdgeChanges delivers one round of edge-version changes: keys that
// vanished from the edges map publish the Missing close frame and drop their
// state; changed keys get a batched detail read, and the processed version
// only advances after the detail read, encode and publish all succeeded.
// Failed keys keep the previous processed version and retry after a bounded,
// jittered backoff while the remaining keys continue.
func (f *KeyedFeed) publishEdgeChanges(
	ctx context.Context,
	snap map[string][]chan Event,
	keys []string,
	edges map[string]string,
	keyState map[string]*keyPollState,
) bool {
	now := time.Now()
	changed := false
	var due []string
	for _, k := range keys {
		edgeVal, ok := edges[k]
		if !ok {
			for _, ch := range snap[k] {
				publishChan(ch, Event{Missing: true})
			}
			delete(keyState, k)
			changed = true
			continue
		}
		st := keyState[k]
		if st == nil {
			st = &keyPollState{}
			keyState[k] = st
		}
		if st.processed == edgeVal {
			continue
		}
		if st.failures > 0 && now.Before(st.notBefore) {
			continue
		}
		due = append(due, k)
	}

	for start := 0; start < len(due) && ctx.Err() == nil; start += detailReadChunkSize {
		chunk := due[start:min(start+detailReadChunkSize, len(due))]
		published, err := f.readDetails(ctx, snap, chunk)
		if err != nil && f.logger != nil {
			f.logger.Debug("SSE feed batched detail read failed; scheduling per-key retries",
				slog.String("feed", f.name),
				slog.Int("keys", len(chunk)),
				slog.String("error", err.Error()),
			)
		}
		for _, k := range chunk {
			st := keyState[k]
			if published[k] {
				st.processed = edges[k]
				st.failures = 0
				st.notBefore = time.Time{}
				changed = true
				continue
			}
			// Keep processed at the last fully published version and schedule
			// a bounded, jittered retry so the same edge version — often a
			// terminal state that never updates again — is retried, not
			// skipped.
			st.failures++
			st.notBefore = now.Add(f.nextKeyRetryDelay(st.failures))
			if f.metrics != nil {
				f.metrics.Increment("sse.detail_retry_scheduled", 1)
			}
			if f.logger != nil {
				f.logger.Debug("SSE feed detail read failed; per-key retry scheduled",
					slog.String("feed", f.name),
					slog.String("key", k),
					slog.Int("attempt", st.failures),
				)
			}
		}
	}
	return changed
}

func (f *KeyedFeed) runPoller(ctx context.Context) {
	defer f.pollerWg.Done()

	keyState := make(map[string]*keyPollState)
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
		// The exit decision and the running-flag clear share one critical
		// section: a Subscribe landing concurrently either completes before
		// this check (this poller serves it) or after the clear (it then sees
		// pollerRunning==false and starts a fresh poller). The previous shape
		// — snapshot under the lock, deferred clear after return — let a
		// subscribe observe the stale running flag and never start a poller,
		// stranding the feed.
		f.mu.Lock()
		if ctx.Err() != nil || len(f.subscribers) == 0 {
			if f.pollerExitHook != nil {
				f.pollerExitHook()
			}
			f.pollerRunning = false
			f.mu.Unlock()
			return
		}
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
		f.mu.Unlock()

		if f.isInProcessBusActive() {
			// Single-instance in-process bus active: zero SQLite edge polling
			// while staying ready to resume if a peer joins. Stale per-key
			// state is dropped so resumed polling re-reads every key.
			clear(keyState)
			resetTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				continue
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
				continue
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
				continue
			case <-topoWake:
			case <-timer.C:
			}
			continue
		}
		if f.metrics != nil && f.pollMetricName != "" {
			f.metrics.Increment(f.pollMetricName, 1)
		}

		changed := f.publishEdgeChanges(ctx, snap, keys, edges, keyState)

		// Drop state for keys without subscribers: unsubscribe (and any other
		// key loss) must not leave stale processed versions behind.
		for k := range keyState {
			if _, ok := snap[k]; !ok {
				delete(keyState, k)
			}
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
			continue
		case <-topoWake:
		case <-timer.C:
		}
	}
}
