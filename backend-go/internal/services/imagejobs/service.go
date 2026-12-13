package imagejobs

import (
	"container/list"
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/webhook"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const (
	MaxGenerateJobs                   = 100
	GenerateJobPersistIntervalSecs    = 0.75
	previewCacheEntryFallbackMaxBytes = 4 * 1024 * 1024
	// previewCacheMaxTotalBytes bounds the total resident bytes of cached
	// preview data URLs (LRU eviction beyond it), so the entry-count ×
	// entry-size worst case cannot balloon the process.
	previewCacheMaxTotalBytes = 64 * 1024 * 1024
)

// PreviewFrame holds one cached or live streamed partial image preview.
type PreviewFrame struct {
	JobID             string `json:"job_id"`
	UnitIndex         int    `json:"unit_index"`
	CallIndex         int    `json:"call_index"`
	PartialImageIndex int    `json:"partial_image_index"`
	Sequence          int    `json:"sequence"`
	MimeType          string `json:"mime_type"`
	DataURL           string `json:"data_url"`
	BytesLen          int    `json:"-"`
}

// Dependencies configures Service creation.
type Dependencies struct {
	CfgStore      *config.Store
	DB            *db.DB
	Store         *ijstore.Store
	Gallery       *gallery.Store
	Settings      *settings.Store
	Coord         *coordination.Store
	Upstream      *upstream.Service
	Webhook       *webhook.Service
	ClientPool    *httpx.ClientPool
	Metrics       *observability.MetricsStore
	SSELimiter    *ssefeed.Limiter
	Topology      *ssefeed.InstanceTopology
	Logger        *slog.Logger
	KickThumbnail func()
	// PollCtxFn supplies the SSE edge-poller parent context (app shutdown
	// lifecycle); nil falls back to the first subscriber's request context.
	PollCtxFn func() context.Context
}

// Service coordinates image job admission, execution, SSE publication, and cleanup.
type Service struct {
	cfgStore      *config.Store
	db            *db.DB
	store         *ijstore.Store
	gallery       *gallery.Store
	settings      *settings.Store
	coord         *coordination.Store
	upstream      *upstream.Service
	webhook       *webhook.Service
	pool          *httpx.ClientPool
	metrics       *observability.MetricsStore
	sseLimiter    *ssefeed.Limiter
	topology      *ssefeed.InstanceTopology
	logger        *slog.Logger
	kickThumbnail func()

	kickCh chan struct{}

	mu              sync.Mutex
	jobs            map[string]generation.GenerateJobStatus
	lastPersistAt   map[string]time.Time
	lastAggAt       map[string]time.Time
	previews        map[string]map[previewSlotKey]PreviewFrame
	previewLRU      *list.List
	previewElems    map[previewSlotKeyWithJob]*list.Element
	previewBytesSum int

	sseMu        sync.Mutex
	sseFeeds     atomic.Pointer[sseFeedPair]
	ssePollCtxFn func() context.Context
	// P2-2: one coalesced active-list refresh replaces the per-job timer map;
	// listRefreshPending/listRefreshTimer are guarded by sseMu.
	listRefreshPending bool
	listRefreshTimer   *time.Timer

	// settleBlockHook, when non-nil, runs inside unit settlement right before
	// the final image reference commit; tests fault-inject long
	// post-processing stalls through it (P1-1). Production leaves it nil.
	settleBlockHook func(ctx context.Context)
}

// sseFeedPair bundles the two job SSE feeds for one atomic load on publish
// paths; a stored pair is immutable once published.
type sseFeedPair struct {
	jobFeed  *ssefeed.KeyedFeed
	listFeed *ssefeed.KeyedFeed
}

type previewSlotKey struct {
	unitIndex int
	callIndex int
}

type previewSlotKeyWithJob struct {
	jobID     string
	unitIndex int
	callIndex int
}

// NewService constructs a fully wired imagejobs Service.
func NewService(deps Dependencies) *Service {
	pool := deps.ClientPool
	if pool == nil && deps.CfgStore != nil {
		pool = httpx.NewClientPool(nil, httpx.WithConfigStore(deps.CfgStore))
	}
	up := deps.Upstream
	if up == nil && deps.CfgStore != nil {
		up = upstream.NewService(deps.CfgStore, pool, nil)
	}
	wh := deps.Webhook
	if wh == nil && deps.CfgStore != nil {
		wh = webhook.NewService(deps.CfgStore, pool, deps.Logger, deps.Metrics)
	}
	return &Service{
		cfgStore:      deps.CfgStore,
		ssePollCtxFn:  deps.PollCtxFn,
		db:            deps.DB,
		store:         deps.Store,
		gallery:       deps.Gallery,
		settings:      deps.Settings,
		coord:         deps.Coord,
		upstream:      up,
		webhook:       wh,
		pool:          pool,
		metrics:       deps.Metrics,
		sseLimiter:    deps.SSELimiter,
		topology:      deps.Topology,
		logger:        deps.Logger,
		kickThumbnail: deps.KickThumbnail,
		kickCh:        make(chan struct{}, 1),
		jobs:          make(map[string]generation.GenerateJobStatus),
		lastPersistAt: make(map[string]time.Time),
		lastAggAt:     make(map[string]time.Time),
		previews:      make(map[string]map[previewSlotKey]PreviewFrame),
		previewLRU:    list.New(),
		previewElems:  make(map[previewSlotKeyWithJob]*list.Element),
	}
}

// AdjustUpstreamBudgetCapacity resizes the shared upstream download budget
// after a config reload (P1-5): in-flight borrows keep their weight and new
// admissions pause until they fit the new capacity.
func (s *Service) AdjustUpstreamBudgetCapacity(limitBytes int64) {
	if s.upstream != nil {
		s.upstream.AdjustBudgetCapacity(limitBytes)
	}
}

// SetSSEPollContext routes lazily built feeds' edge pollers to the
// app-managed background context so they terminate during shutdown.
func (s *Service) SetSSEPollContext(fn func() context.Context) {
	s.ssePollCtxFn = fn
}

// WaitSSEFeeds blocks until the job and list feeds' edge pollers exit; a nil
// snapshot (feeds never built) returns immediately.
func (s *Service) WaitSSEFeeds() {
	if pair := s.sseFeeds.Load(); pair != nil {
		if pair.jobFeed != nil {
			pair.jobFeed.Wait()
		}
		if pair.listFeed != nil {
			pair.listFeed.Wait()
		}
	}
}

// SetSSEFeeds attaches the single-job and jobs-list SSE feeds.
func (s *Service) SetSSEFeeds(jobFeed, listFeed *ssefeed.KeyedFeed) {
	s.sseMu.Lock()
	s.sseFeeds.Store(&sseFeedPair{jobFeed: jobFeed, listFeed: listFeed})
	topo := s.topology
	s.sseMu.Unlock()
	if topo != nil {
		if jobFeed != nil {
			jobFeed.SetTopology(topo)
		}
		if listFeed != nil {
			listFeed.SetTopology(topo)
		}
	}
}

// Kick wakes the image unit claim dispatcher immediately after an enqueue.
func (s *Service) Kick() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

func (s *Service) incMetric(name string, delta int64) {
	if s.metrics != nil && delta > 0 {
		s.metrics.Increment(name, delta)
	}
}

func (s *Service) rememberJobMemory(jobID string, status generation.GenerateJobStatus) {
	s.mu.Lock()
	s.jobs[jobID] = status
	s.mu.Unlock()
}

func (s *Service) dropJobMemory(jobID string) {
	s.mu.Lock()
	delete(s.jobs, jobID)
	delete(s.lastPersistAt, jobID)
	delete(s.lastAggAt, jobID)
	s.clearJobPreviewsLocked(jobID)
	s.mu.Unlock()
}

func (s *Service) noteParentAggregated(jobID string) {
	s.mu.Lock()
	if s.lastAggAt == nil {
		s.lastAggAt = make(map[string]time.Time)
	}
	s.lastAggAt[jobID] = time.Now()
	s.mu.Unlock()
}

func (s *Service) markIntermediateAggregateIfDue(jobID string, minInterval time.Duration) bool {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.lastAggAt[jobID]; ok && now.Sub(last) < minInterval {
		return false
	}
	if s.lastAggAt == nil {
		s.lastAggAt = make(map[string]time.Time)
	}
	s.lastAggAt[jobID] = now
	return true
}

func (s *Service) ClearUnitPreviews(jobID string, unitIndex int) {
	s.mu.Lock()
	slots := s.previews[jobID]
	if len(slots) > 0 {
		for k, f := range slots {
			if k.unitIndex == unitIndex {
				s.previewBytesSum -= f.BytesLen
				if s.previewBytesSum < 0 {
					s.previewBytesSum = 0
				}
				delete(slots, k)
				s.removePreviewLRULocked(previewSlotKeyWithJob{jobID: jobID, unitIndex: k.unitIndex, callIndex: k.callIndex})
			}
		}
		if len(slots) == 0 {
			delete(s.previews, jobID)
		}
	}
	s.mu.Unlock()
}

func (s *Service) clearJobPreviewsLocked(jobID string) {
	if slots := s.previews[jobID]; slots != nil {
		for _, f := range slots {
			s.previewBytesSum -= f.BytesLen
		}
		if s.previewBytesSum < 0 {
			s.previewBytesSum = 0
		}
		for k := range slots {
			s.removePreviewLRULocked(previewSlotKeyWithJob{jobID: jobID, unitIndex: k.unitIndex, callIndex: k.callIndex})
		}
	}
	delete(s.previews, jobID)
}

// removePreviewLRULocked drops one slot from the LRU list; callers hold s.mu.
func (s *Service) removePreviewLRULocked(orderKey previewSlotKeyWithJob) {
	if el, ok := s.previewElems[orderKey]; ok {
		s.previewLRU.Remove(el)
		delete(s.previewElems, orderKey)
	}
}

// touchPreviewLRULocked records orderKey as most-recently-used; callers hold s.mu.
func (s *Service) touchPreviewLRULocked(orderKey previewSlotKeyWithJob) {
	if el, ok := s.previewElems[orderKey]; ok {
		s.previewLRU.Remove(el)
	}
	s.previewElems[orderKey] = s.previewLRU.PushBack(orderKey)
}

// PublishPreview caches (bounded) and publishes one partial image frame.
// Full SSE/cache eviction is refined in Step 3 events.go; safe baseline implementation lives here.
func (s *Service) PublishPreview(frame PreviewFrame) {
	cfg := s.cfgStore.Load()
	maxEntryBytes := previewCacheEntryFallbackMaxBytes
	if cfg != nil && cfg.PreviewCacheMaxEntryMB > 0 {
		maxEntryBytes = cfg.PreviewCacheMaxEntryMB * 1024 * 1024
	}
	frame.BytesLen = len(frame.DataURL)
	if frame.BytesLen <= maxEntryBytes {
		maxEntries := 200
		if cfg != nil && cfg.PreviewCacheMaxEntries > 0 {
			maxEntries = cfg.PreviewCacheMaxEntries
		}
		s.mu.Lock()
		slots, ok := s.previews[frame.JobID]
		if !ok {
			slots = make(map[previewSlotKey]PreviewFrame)
			s.previews[frame.JobID] = slots
		}
		key := previewSlotKey{unitIndex: frame.UnitIndex, callIndex: frame.CallIndex}
		orderKey := previewSlotKeyWithJob{
			jobID: frame.JobID, unitIndex: frame.UnitIndex, callIndex: frame.CallIndex,
		}
		if old, exists := slots[key]; exists {
			s.previewBytesSum -= old.BytesLen
			s.touchPreviewLRULocked(orderKey)
		} else if maxEntries > 0 {
			for s.previewLRU.Len() >= maxEntries {
				s.evictPreviewSlotLocked(s.previewLRU.Front().Value.(previewSlotKeyWithJob))
			}
			s.touchPreviewLRULocked(orderKey)
		}
		slots[key] = frame
		s.previewBytesSum += frame.BytesLen
		// Total-bytes LRU bound; never below one entry so the new frame survives.
		maxTotalBytes := max(previewCacheMaxTotalBytes, maxEntryBytes)
		for s.previewBytesSum > maxTotalBytes && s.previewLRU.Len() > 0 {
			s.evictPreviewSlotLocked(s.previewLRU.Front().Value.(previewSlotKeyWithJob))
		}
		s.mu.Unlock()
	}
	s.notifyPreviewSubscribers(frame)
}

// evictPreviewSlotLocked removes the slot addressed by an order entry and
// keeps the byte budget in sync; missing slots (already cleared per-unit or
// per-job) are a no-op.
func (s *Service) evictPreviewSlotLocked(entry previewSlotKeyWithJob) {
	s.removePreviewLRULocked(entry)
	if js := s.previews[entry.jobID]; js != nil {
		key := previewSlotKey{unitIndex: entry.unitIndex, callIndex: entry.callIndex}
		if f, ok := js[key]; ok {
			s.previewBytesSum -= f.BytesLen
			if s.previewBytesSum < 0 {
				s.previewBytesSum = 0
			}
			delete(js, key)
			if len(js) == 0 {
				delete(s.previews, entry.jobID)
			}
		}
	}
}

func (s *Service) notifyPreviewSubscribers(frame PreviewFrame) {
	// Hot path per preview frame: read the immutable feed pair without
	// touching sseMu; the slow path only runs before first initialization.
	var jf *ssefeed.KeyedFeed
	if pair := s.sseFeeds.Load(); pair != nil {
		jf = pair.jobFeed
	} else {
		jf, _ = s.ensureSSEFeeds()
	}
	if jf != nil {
		jf.Publish(frame.JobID, ssefeed.Event{Event: "preview", Data: frame})
	}
}

// PublishGenerateJobRow updates in-memory state, broadcasts SSE events, and dispatches one-shot webhook on terminal transition.
func (s *Service) PublishGenerateJobRow(ctx context.Context, row *ijstore.JobRecord, dispatchWebhook bool) generation.GenerateJobStatus {
	status := row.ToGenerateJobStatus()
	isTerminal := !ijstore.ActiveStatuses[row.Status]
	if isTerminal {
		s.dropJobMemory(row.JobID)
	} else {
		s.rememberJobMemory(row.JobID, status)
	}
	s.broadcastJobStatus(status, !isTerminal)
	if isTerminal && dispatchWebhook && s.webhook != nil {
		if whURL, err := s.store.PopGenerateJobWebhook(ctx, row.JobID); err == nil && whURL != "" {
			s.webhook.DeliverAsync(whURL, status)
		}
	}
	return status
}

// DrainWebhooks cancels in-flight webhook deliveries and waits for them to
// stop within ctx's budget. Webhooks are one-shot, so draining prevents
// losing a queued delivery when the process shuts down.
func (s *Service) DrainWebhooks(ctx context.Context) {
	if s.webhook != nil {
		s.webhook.Shutdown(ctx)
	}
}

func (s *Service) broadcastJobStatus(status generation.GenerateJobStatus, debounceList bool) {
	jf, lf := s.ensureSSEFeeds()
	if jf != nil {
		jf.Publish(status.JobID, ssefeed.Event{Event: "job", Data: status})
	}
	if lf == nil {
		return
	}
	if !debounceList {
		s.cancelListDebounce()
		if !ijstore.ActiveStatuses[status.Status] {
			lf.Publish("all", ssefeed.Event{Event: "job", Data: status})
		}
		s.publishActiveList()
		return
	}
	s.scheduleListDebounce()
}

// SubscribeJobEvents subscribes to status events for one generate job. Wakes
// are immediate for locally published transitions (agent image polling uses
// this instead of per-goroutine SQLite re-reads); the cross-instance poller
// backs the subscription when multiple workers are active. Returns a nil
// channel with a no-op unsubscribe when the feed cannot be built.
func (s *Service) SubscribeJobEvents(ctx context.Context, jobID string) (<-chan ssefeed.Event, func()) {
	jf, _ := s.ensureSSEFeeds()
	if jf == nil {
		return nil, func() {}
	}
	ch, unsubscribe := jf.Subscribe(ctx, jobID)
	return ch, unsubscribe
}

// listDebounceInterval coalesces active-list refreshes; terminal transitions
// always publish immediately instead of waiting out this window.
const listDebounceInterval = 120 * time.Millisecond

// publishActiveList snapshots and publishes the full active list while holding
// sseMu so concurrent list publishers cannot reorder frames: a debounced
// snapshot published after a newer terminal snapshot would otherwise overwrite
// fresh state with stale data. Lock order is sseMu -> s.mu (SnapshotActiveJobs);
// no path takes sseMu while holding s.mu.
func (s *Service) publishActiveList() {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	var lf *ssefeed.KeyedFeed
	if pair := s.sseFeeds.Load(); pair != nil {
		lf = pair.listFeed
	}
	if lf == nil {
		return
	}
	lf.Publish("all", ssefeed.Event{Event: "jobs", Data: s.SnapshotActiveJobs()})
}

func (s *Service) cancelListDebounce() {
	s.sseMu.Lock()
	if s.listRefreshTimer != nil {
		s.listRefreshTimer.Stop()
		s.listRefreshTimer = nil
	}
	s.listRefreshPending = false
	s.sseMu.Unlock()
}

// scheduleListDebounce coalesces active-list refreshes into one pending flag
// and a single timer, replacing the per-job timer map: N jobs updating in the
// same window used to schedule N timers, each sorting and publishing the full
// active list (P2-2).
func (s *Service) scheduleListDebounce() {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	if s.listRefreshPending {
		return
	}
	s.listRefreshPending = true
	s.listRefreshTimer = time.AfterFunc(listDebounceInterval, s.fireListDebounce)
}

func (s *Service) fireListDebounce() {
	s.sseMu.Lock()
	if !s.listRefreshPending {
		s.sseMu.Unlock()
		return
	}
	s.listRefreshPending = false
	s.listRefreshTimer = nil
	var lf *ssefeed.KeyedFeed
	if pair := s.sseFeeds.Load(); pair != nil {
		lf = pair.listFeed
	}
	if lf == nil {
		s.sseMu.Unlock()
		return
	}
	lf.Publish("all", ssefeed.Event{Event: "jobs", Data: s.SnapshotActiveJobs()})
	s.sseMu.Unlock()
}

// StoreGenerateJob updates job status in memory and throttles DB persistence for non-terminal updates.
func (s *Service) StoreGenerateJob(ctx context.Context, jobID string, updates func(cur *ijstore.JobRecord) *ijstore.JobRecord, persist bool) (*ijstore.JobRecord, error) {
	cur, err := s.store.GetGenerateJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		now := utils.UTCNow(time.Now().UTC())
		cur = &ijstore.JobRecord{JobID: jobID, Status: "queued", CreatedAt: now, UpdatedAt: now}
	}
	next := updates(cur)
	if next == nil {
		return cur, nil
	}
	next.JobID = jobID
	next.UpdatedAt = utils.UTCNow(time.Now().UTC())
	if next.CreatedAt == "" {
		next.CreatedAt = next.UpdatedAt
	}

	if !ijstore.ActiveStatuses[next.Status] {
		row, written, err := s.store.TransitionGenerateJobToTerminal(ctx, jobID, func(c *ijstore.JobRecord) *ijstore.JobRecord {
			return updates(c)
		})
		if err != nil {
			return nil, err
		}
		if row == nil {
			s.dropJobMemory(jobID)
			s.broadcastJobStatus(next.ToGenerateJobStatus(), false)
			return next, nil
		}
		s.PublishGenerateJobRow(ctx, row, written)
		return row, nil
	}

	if persist || s.shouldPersist(jobID, next.Status) {
		row, wrote, err := s.store.UpsertGenerateJobGuarded(ctx, next)
		if err != nil {
			return nil, err
		}
		if !wrote {
			if fresh, ferr := s.store.GetGenerateJob(ctx, jobID); ferr == nil && fresh != nil {
				s.PublishGenerateJobRow(ctx, fresh, false)
				return fresh, nil
			}
		}
		s.PublishGenerateJobRow(ctx, row, false)
		return row, nil
	}
	s.PublishGenerateJobRow(ctx, next, false)
	return next, nil
}

func (s *Service) shouldPersist(jobID, status string) bool {
	if status != "running" {
		return true
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.lastPersistAt[jobID]
	if !ok || now.Sub(prev) >= time.Duration(GenerateJobPersistIntervalSecs*float64(time.Second)) {
		s.lastPersistAt[jobID] = now
		return true
	}
	return false
}

// SetGenerateJobProgress updates volatile in-memory progress and emits a debounced SSE job event.
func (s *Service) SetGenerateJobProgress(jobID, stage, message, operation string) {
	s.mu.Lock()
	job, ok := s.jobs[jobID]
	if !ok {
		s.mu.Unlock()
		return
	}
	now := utils.UTCNow(time.Now().UTC())
	job.Status = "running"
	job.Stage = &stage
	job.Message = &message
	job.Operation = &operation
	job.UpdatedAt = &now
	s.jobs[jobID] = job
	s.mu.Unlock()
	s.broadcastJobStatus(job, true)
}
