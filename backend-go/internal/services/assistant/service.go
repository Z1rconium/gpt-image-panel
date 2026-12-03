// Package assistant implements AI Assistant services and the batch gallery AI analyze dispatcher.
package assistant

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/llmclient"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

// Service implements all AI Assistant text, vision, prompt-optimization, health, and batch-analyze workflows.
type Service struct {
	cfgStore       *config.Store
	coord          *coordination.Store
	settings       *settingsstore.Store
	gallery        *gallerystore.Store
	imageJobs      *ijstore.Store
	galleryJobs    *galleryjobs.Service
	visionPreviews *visionpreviews.Service
	pool           *httpx.ClientPool
	llm            *llmclient.Client
	client         *assistantclient.Client
	upstreamSvc    *upstream.Service
	metrics        *observability.MetricsStore
	logger         *slog.Logger
	slots          *SlotLimiter
	nowFn          func() time.Time

	promptCacheMu          sync.Mutex
	cachedPromptPath       string
	cachedPromptMTimeValid bool
	cachedPromptMTime      time.Time
	cachedPrompt           string
}

// Option customizes Service construction.
type Option func(*Service)

// WithAssistantClient overrides the Assistant HTTP client (for tests).
func WithAssistantClient(c *assistantclient.Client) Option {
	return func(s *Service) { s.client = c }
}

// WithHTTPPool injects a shared outbound HTTP client pool.
func WithHTTPPool(pool *httpx.ClientPool) Option {
	return func(s *Service) { s.pool = pool }
}

// WithUpstreamService overrides the upstream image generation client used by prompt/optimize (for tests).
func WithUpstreamService(u *upstream.Service) Option {
	return func(s *Service) { s.upstreamSvc = u }
}

// WithLogger overrides the service logger.
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) { s.logger = l }
}

// WithNowFunc overrides wall clock lookup (for deterministic tests).
func WithNowFunc(fn func() time.Time) Option {
	return func(s *Service) { s.nowFn = fn }
}

// NewService constructs an AI Assistant Service.
func NewService(
	cfgStore *config.Store,
	coord *coordination.Store,
	settings *settingsstore.Store,
	gallery *gallerystore.Store,
	imageJobs *ijstore.Store,
	galleryJobs *galleryjobs.Service,
	visionPreviews *visionpreviews.Service,
	metrics *observability.MetricsStore,
	opts ...Option,
) *Service {
	var cfg *config.Config
	if cfgStore != nil {
		cfg = cfgStore.Load()
	}
	s := &Service{
		cfgStore:       cfgStore,
		coord:          coord,
		settings:       settings,
		gallery:        gallery,
		imageJobs:      imageJobs,
		galleryJobs:    galleryJobs,
		visionPreviews: visionPreviews,
		metrics:        metrics,
		logger:         slog.Default(),
		nowFn:          func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.pool == nil {
		s.pool = httpx.NewClientPool(cfg)
	}
	s.llm = llmclient.NewClient(cfgStore, s.pool)
	if s.client == nil {
		s.client = assistantclient.NewClient(cfgStore, s.pool)
	}
	if s.upstreamSvc == nil {
		s.upstreamSvc = upstream.NewService(cfg, s.pool, nil)
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	s.slots = NewSlotLimiter(cfgStore, coord, metrics, s.logger, s.nowFn)
	return s
}

func (s *Service) now() time.Time {
	return s.nowFn().UTC()
}

// Drain waits for in-flight Assistant slot cleanups during process shutdown.
func (s *Service) Drain() {
	if s != nil && s.slots != nil {
		s.slots.Drain()
	}
}

// WithAgentSlot acquires an AI Assistant slot, waiting up to maxWait if all slots are occupied.
func (s *Service) WithAgentSlot(ctx context.Context, timeoutSeconds int, maxWait time.Duration, fn func(slotCtx context.Context) error) error {
	if s == nil || s.slots == nil {
		return fn(ctx)
	}
	return s.slots.WithSlotWait(ctx, timeoutSeconds, maxWait, fn)
}
