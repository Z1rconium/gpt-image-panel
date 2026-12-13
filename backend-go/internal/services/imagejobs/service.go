package imagejobs

import (
	"context"
	"log/slog"
	"slices"
	"sync"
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
	previewOrder    []previewSlotKeyWithJob
	previewBytesSum int

	sseMu        sync.Mutex
	jobFeed      *ssefeed.KeyedFeed
	listFeed     *ssefeed.KeyedFeed
	listDebounce map[string]*time.Timer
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
		pool = httpx.NewClientPool(deps.CfgStore.Load())
	}
	up := deps.Upstream
	if up == nil && deps.CfgStore != nil {
		up = upstream.NewService(deps.CfgStore.Load(), pool, nil)
	}
	wh := deps.Webhook
	if wh == nil && deps.CfgStore != nil {
		wh = webhook.NewService(deps.CfgStore, pool, deps.Logger)
	}
	return &Service{
		cfgStore:      deps.CfgStore,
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
		listDebounce:  make(map[string]*time.Timer),
	}
}

// SetSSEFeeds attaches the single-job and jobs-list SSE feeds.
func (s *Service) SetSSEFeeds(jobFeed, listFeed *ssefeed.KeyedFeed) {
	s.sseMu.Lock()
	s.jobFeed = jobFeed
	s.listFeed = listFeed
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
			}
		}
		if len(slots) == 0 {
			delete(s.previews, jobID)
		}
		s.previewOrder = slices.DeleteFunc(s.previewOrder, func(e previewSlotKeyWithJob) bool {
			return e.jobID == jobID && e.unitIndex == unitIndex
		})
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
		s.previewOrder = slices.DeleteFunc(s.previewOrder, func(e previewSlotKeyWithJob) bool {
			return e.jobID == jobID
		})
	}
	delete(s.previews, jobID)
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
			if idx := slices.Index(s.previewOrder, orderKey); idx >= 0 {
				s.previewOrder = append(slices.Delete(s.previewOrder, idx, idx+1), orderKey)
			}
		} else if maxEntries > 0 {
			for len(s.previewOrder) >= maxEntries {
				oldest := s.previewOrder[0]
				s.previewOrder = s.previewOrder[1:]
				s.evictPreviewSlotLocked(oldest)
			}
			s.previewOrder = append(s.previewOrder, orderKey)
		}
		slots[key] = frame
		s.previewBytesSum += frame.BytesLen
		// Total-bytes LRU bound; never below one entry so the new frame survives.
		maxTotalBytes := max(previewCacheMaxTotalBytes, maxEntryBytes)
		for s.previewBytesSum > maxTotalBytes && len(s.previewOrder) > 0 {
			oldest := s.previewOrder[0]
			s.previewOrder = s.previewOrder[1:]
			s.evictPreviewSlotLocked(oldest)
		}
		s.mu.Unlock()
	}
	s.notifyPreviewSubscribers(frame)
}

// evictPreviewSlotLocked removes the slot addressed by an order entry and
// keeps the byte budget in sync; missing slots (already cleared per-unit or
// per-job) are a no-op.
func (s *Service) evictPreviewSlotLocked(entry previewSlotKeyWithJob) {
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
	s.sseMu.Lock()
	jf := s.jobFeed
	s.sseMu.Unlock()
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
	if lf != nil {
		if !debounceList {
			s.cancelListDebounce(status.JobID)
			if !ijstore.ActiveStatuses[status.Status] {
				lf.Publish("all", ssefeed.Event{Event: "job", Data: status})
			}
			activeList := s.SnapshotActiveJobs()
			lf.Publish("all", ssefeed.Event{Event: "jobs", Data: activeList})
			return
		}
		s.scheduleListDebounce(status)
	}
}

func (s *Service) cancelListDebounce(jobID string) {
	s.sseMu.Lock()
	if t := s.listDebounce[jobID]; t != nil {
		t.Stop()
		delete(s.listDebounce, jobID)
	}
	s.sseMu.Unlock()
}

func (s *Service) scheduleListDebounce(status generation.GenerateJobStatus) {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	if t := s.listDebounce[status.JobID]; t != nil {
		t.Stop()
	}
	s.listDebounce[status.JobID] = time.AfterFunc(120*time.Millisecond, func() {
		s.sseMu.Lock()
		delete(s.listDebounce, status.JobID)
		lf := s.listFeed
		s.sseMu.Unlock()
		if lf != nil {
			lf.Publish("all", ssefeed.Event{Event: "jobs", Data: s.SnapshotActiveJobs()})
		}
	})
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
