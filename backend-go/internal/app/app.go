// Package app provides the single runtime composition root for stores, shared transports, services, and worker lifecycles.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	accesssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/access"
	agentsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/agent"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	gallerymaintenance "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_maintenance"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
	runtimemetrics "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/runtime_metrics"
	settingssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
	snippetsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/snippets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/thumbnails"
)

// Option customizes app Container construction (primarily for tests).
type Option func(*options)

type options struct {
	db      *db.DB
	metrics *observability.MetricsStore
}

// WithDB attaches a pre-opened SQLite DB (Container will not close it on Shutdown).
func WithDB(database *db.DB) Option {
	return func(o *options) { o.db = database }
}

// WithMetrics attaches a custom MetricsStore.
func WithMetrics(m *observability.MetricsStore) Option {
	return func(o *options) { o.metrics = m }
}

// Container owns the runtime graph of stores, shared transports, domain services, and background workers.
type Container struct {
	CfgStore *config.Store
	Logger   *slog.Logger

	DB         *db.DB
	Metrics    *observability.MetricsStore
	Reloader   *db.OverallConfigReloader
	HTTPPool   *httpx.ClientPool
	WorkerID   string
	Topology   *ssefeed.InstanceTopology
	SSELimiter *ssefeed.Limiter

	Coord          *coordination.Store
	Gallery        *gallerystore.Store
	Snippets       *snippetsstore.Store
	Settings       *settingsstore.Store
	Thumbnails     *thumbnails.Store
	ImageJobsStore *ijstore.Store
	AgentStore     *agentstore.Store

	RuntimeMetrics *runtimemetrics.Service
	GalleryJobs    *galleryjobs.Service
	GalleryMaint   *gallerymaintenance.Service
	ImageJobs      *imagejobs.Service
	VisionPreviews *visionpreviews.Service
	SettingsSvc    *settingssvc.Service
	AssistantSvc   *assistantsvc.Service
	AgentSvc       *agentsvc.Service
	AccessSvc      *accesssvc.Service

	ownsDB   bool
	bgMu     sync.Mutex
	bgCancel context.CancelFunc
	bgWg     sync.WaitGroup
	pollCtx  *pollCtxState
}

// pollCtxState hands SSE feed edge pollers a context that follows the
// container's background-worker lifecycle: Background until StartWorkers
// runs, then the shared bgCtx that Shutdown cancels.
type pollCtxState struct {
	mu  sync.Mutex
	ctx context.Context
}

func (p *pollCtxState) get() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx != nil {
		return p.ctx
	}
	return context.Background()
}

func (p *pollCtxState) set(ctx context.Context) {
	p.mu.Lock()
	p.ctx = ctx
	p.mu.Unlock()
}

// New constructs and wires the application Container. When WithDB is omitted, it verifies writable storage,
// opens SQLite, ensures/handshakes schema, and synchronizes env-backed overall_config_values rows.
func New(ctx context.Context, cfgStore *config.Store, logger *slog.Logger, opts ...Option) (*Container, error) {
	if cfgStore == nil {
		return nil, errors.New("app.New requires non-nil cfgStore")
	}
	if logger == nil {
		logger = slog.Default()
	}
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	metrics := o.metrics
	if metrics == nil {
		metrics = observability.NewMetricsStore(2048)
	}

	cfg := cfgStore.Load()
	database := o.db
	ownsDB := false
	if database == nil {
		if err := db.VerifyStorageWritable(cfg, logger); err != nil {
			return nil, err
		}
		opened, err := db.Open(cfgStore, metrics, logger)
		if err != nil {
			return nil, fmt.Errorf("open sqlite database: %w", err)
		}
		database = opened
		ownsDB = true

		if err := database.EnsureSchema(ctx); err != nil {
			_ = database.Close()
			return nil, fmt.Errorf("ensure sqlite schema failed: %w", err)
		}
		if err := database.HandshakeSchema(ctx); err != nil {
			_ = database.Close()
			return nil, fmt.Errorf("sqlite schema handshake failed: %w", err)
		}
		if _, scrubbed, err := database.SyncOverallConfigEnvValues(ctx, os.LookupEnv, cfg.AllowPlaintextSecrets, time.Now().UTC()); err != nil {
			_ = database.Close()
			return nil, fmt.Errorf("sync overall_config_values failed: %w", err)
		} else if len(scrubbed) > 0 {
			logger.Warn("Removed legacy plaintext secret overrides from SQLite; rotate any affected credentials and replace them with environment references",
				slog.String("keys", strings.Join(scrubbed, ",")),
			)
		}
	}

	reloader := db.NewOverallConfigReloader(database, cfg, cfgStore)
	// P1-4: persisted overall_config values must land in cfgStore before any
	// pool, semaphore, or download budget below is constructed from cfg. A
	// failed first projection only warns: the next Reload(true) (serve startup)
	// retries before ValidateStartup, and frozen startup values only freeze on
	// that first success.
	if err := reloader.Reload(ctx, true); err != nil {
		logger.Warn("Initial overall_config_values load failed", slog.String("error", err.Error()))
	}
	cfg = cfgStore.Load()

	pool := httpx.NewClientPool(cfg, httpx.WithConfigStore(cfgStore))

	coordStore := coordination.NewStore(database)
	galStore := gallerystore.NewStore(database)
	snipStore := snippetsstore.NewStore(database)
	setStore := settingsstore.NewStore(database, cfgStore)
	thumbStore := thumbnails.NewStore(database, cfgStore)
	ijStore := ijstore.NewStore(database, metrics)
	agStore := agentstore.NewStore(database, cfgStore)

	rmService := runtimemetrics.New(cfgStore, reloader, database, coordStore, metrics, logger)
	workerID := rmService.WorkerID()

	topology := ssefeed.NewInstanceTopology(workerID, ssefeed.DefaultPeerHeartbeatWindow)
	sseLimiter := ssefeed.NewLimiter(cfgStore, coordStore, metrics)
	rmService.SetTopologyRefresh(func(c context.Context) bool {
		single, _ := topology.Refresh(c, coordStore, time.Now().UTC())
		return single
	})

	var maintService *gallerymaintenance.Service
	pollCtx := &pollCtxState{}
	jobOpts := []galleryjobs.Option{
		galleryjobs.WithSSELimiter(sseLimiter),
		galleryjobs.WithTopology(topology),
		galleryjobs.WithSSEPollContext(pollCtx.get),
		galleryjobs.WithKickThumbnail(func() {
			if maintService != nil {
				maintService.KickThumbnail()
			}
		}),
	}
	jobsService := galleryjobs.NewService(cfgStore, coordStore, galStore, setStore, metrics, logger, jobOpts...)
	maintService = gallerymaintenance.NewService(
		cfgStore, coordStore, galStore, setStore, thumbStore, jobsService, metrics, logger,
		gallerymaintenance.WithTopology(topology),
	)

	imageJobsService := imagejobs.NewService(imagejobs.Dependencies{
		CfgStore:      cfgStore,
		PollCtxFn:     pollCtx.get,
		DB:            database,
		Store:         ijStore,
		Gallery:       galStore,
		Settings:      setStore,
		Coord:         coordStore,
		ClientPool:    pool,
		Metrics:       metrics,
		SSELimiter:    sseLimiter,
		Topology:      topology,
		Logger:        logger,
		KickThumbnail: func() { maintService.KickThumbnail() },
	})

	// P1-5: a reloaded UPSTREAM_MEMORY_BUDGET_MB adjusts the live download
	// budget instead of being ignored until restart; in-flight borrows stay
	// counted and new admissions pause until they fit the new capacity.
	reloader.OnChange(func(c *config.Config) {
		if c != nil && c.UpstreamMemoryBudgetMB > 0 {
			imageJobsService.AdjustUpstreamBudgetCapacity(int64(c.UpstreamMemoryBudgetMB) * 1024 * 1024)
		}
	})

	visionPreviews := visionpreviews.NewService(cfgStore, metrics)
	rmService.SetVisionPreviewGauges(visionPreviews.Gauges)
	// A1: only preview-affecting dimensions invalidate the preview cache —
	// an unrelated settings change (webhook URL, poll intervals, ...) used
	// to flush every cached decode.
	var lastVisionCfg atomic.Pointer[config.Config]
	reloader.OnChange(func(c *config.Config) {
		if c == nil {
			return
		}
		if prev := lastVisionCfg.Load(); prev != nil {
			p := *prev
			if p.VisionPreviewMemoryBudgetMB == c.VisionPreviewMemoryBudgetMB &&
				p.AIAssistantImageMaxSide == c.AIAssistantImageMaxSide &&
				p.AIAssistantImageMaxBytes == c.AIAssistantImageMaxBytes &&
				p.MaxImagePixels == c.MaxImagePixels &&
				p.ImageCPUConcurrency == c.ImageCPUConcurrency {
				return
			}
		}
		next := *c
		lastVisionCfg.Store(&next)
		visionPreviews.ClearCache()
	})

	settingsService := settingssvc.NewService(
		cfgStore,
		database,
		setStore,
		settingssvc.WithClientPool(pool),
		settingssvc.WithConfigReloader(reloader),
	)

	assistantService := assistantsvc.NewService(
		cfgStore,
		coordStore,
		setStore,
		galStore,
		ijStore,
		jobsService,
		visionPreviews,
		metrics,
		assistantsvc.WithHTTPPool(pool),
		assistantsvc.WithLogger(logger),
	)
	jobsService.SetAIAnalyzeRunner(assistantService.RunAIAnalyzeJob)

	agentService := agentsvc.NewService(
		cfgStore,
		coordStore,
		agStore,
		galStore,
		imageJobsService,
		assistantService,
		visionPreviews,
		metrics,
		agentsvc.WithHTTPPool(pool),
		agentsvc.WithLogger(logger),
		agentsvc.WithWorkerID(workerID),
		agentsvc.WithSSELimiter(sseLimiter),
		agentsvc.WithTopology(topology),
	)

	accessService := accesssvc.NewService(cfgStore, coordStore, nil)

	return &Container{
		CfgStore:       cfgStore,
		Logger:         logger,
		DB:             database,
		Metrics:        metrics,
		Reloader:       reloader,
		HTTPPool:       pool,
		WorkerID:       workerID,
		Topology:       topology,
		SSELimiter:     sseLimiter,
		Coord:          coordStore,
		Gallery:        galStore,
		Snippets:       snipStore,
		Settings:       setStore,
		Thumbnails:     thumbStore,
		ImageJobsStore: ijStore,
		AgentStore:     agStore,
		RuntimeMetrics: rmService,
		GalleryJobs:    jobsService,
		GalleryMaint:   maintService,
		ImageJobs:      imageJobsService,
		VisionPreviews: visionPreviews,
		SettingsSvc:    settingsService,
		AssistantSvc:   assistantService,
		AgentSvc:       agentService,
		AccessSvc:      accessService,
		ownsDB:         ownsDB,
		pollCtx:        pollCtx,
	}, nil
}

// StartupMaintenance runs one-time boot tasks (heartbeat, cleanup leases, defaults backfill, active-job reconcile, initial metrics).
func (c *Container) StartupMaintenance(ctx context.Context) {
	maintOwner := "startup-maintenance:" + c.WorkerID
	ttl := 600 * time.Second
	now := time.Now().UTC()
	_ = c.Coord.TouchWorkerHeartbeat(ctx, c.WorkerID, 0, now)
	_, _ = c.Topology.Refresh(ctx, c.Coord, now)
	if acquired, lErr := c.Coord.AcquireBackgroundLease(ctx, "startup_maintenance", maintOwner, now.Add(300*time.Second), now, &ttl); lErr == nil && acquired {
		if err := c.GalleryMaint.CleanupStaleExportFilesOnce(ctx); err != nil {
			c.Logger.Warn("Initial stale export file cleanup failed", slog.String("error", err.Error()))
		}
		if err := c.ImageJobs.CleanupStaleEditSources(ctx); err != nil {
			c.Logger.Warn("Initial stale edit source cleanup failed", slog.String("error", err.Error()))
		}
		if err := c.GalleryMaint.CleanupOrphanMasksOnce(ctx, c.ImageJobsStore.ListPersistedMaskJobStems); err != nil {
			c.Logger.Warn("Initial orphan mask cleanup failed", slog.String("error", err.Error()))
		}
		_, _ = c.Coord.CompleteBackgroundLease(ctx, "startup_maintenance", maintOwner, time.Now().UTC())
	}
	if err := c.Settings.BackfillDefaultsIfEmpty(ctx); err != nil {
		c.Logger.Warn("Initial settings backfill failed", slog.String("error", err.Error()))
	}
	if _, err := c.ImageJobs.ReconcileActiveJobs(ctx); err != nil {
		c.Logger.Warn("Initial active image jobs reconcile failed", slog.String("error", err.Error()))
	}
	if err := c.RuntimeMetrics.RefreshOnce(ctx); err != nil {
		c.Logger.Warn("Initial runtime metrics refresh failed", slog.String("error", err.Error()))
	}
}

// supervisor constants bound restarts of background loops that exit with an
// unexpected error or panic (A3): recoverable loops restart with backoff,
// then give up loudly instead of crashing the process or dying silently.
const (
	supervisorMaxRestarts    = 5
	supervisorRestartBackoff = 1 * time.Second
	supervisorMaxBackoff     = 30 * time.Second
)

// runWorkerLoop invokes fn, converting a panic into an error so the
// supervisor — not process exit — decides what a background failure means.
func runWorkerLoop(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn(ctx)
}

// StartWorkers launches all enabled background dispatchers and maintenance loops.
func (c *Container) StartWorkers() {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	if c.bgCancel != nil {
		return
	}
	bgCtx, cancel := context.WithCancel(context.Background())
	c.bgCancel = cancel
	if c.pollCtx != nil {
		c.pollCtx.set(bgCtx)
	}

	// Supervised start: an unexpected worker exit is logged with the stop
	// reason, retried with backoff up to supervisorMaxRestarts, and given
	// up loudly; ctx cancellation and clean (nil) returns never restart.
	startWorker := func(name string, fn func(context.Context) error) {
		c.bgWg.Add(1)
		go func() {
			defer c.bgWg.Done()
			backoff := supervisorRestartBackoff
			for attempt := 0; ; attempt++ {
				err := runWorkerLoop(bgCtx, fn)
				if err == nil || errors.Is(err, context.Canceled) || bgCtx.Err() != nil {
					if err != nil {
						c.Logger.Info("Background worker stopped on shutdown",
							slog.String("worker", name), slog.String("error", err.Error()))
					}
					return
				}
				if attempt >= supervisorMaxRestarts {
					c.Logger.Error("Background worker gave up after repeated failures",
						slog.String("worker", name),
						slog.String("error", err.Error()),
						slog.Int("restarts", attempt),
					)
					return
				}
				c.Logger.Warn("Background worker stopped unexpectedly; restarting",
					slog.String("worker", name),
					slog.String("error", err.Error()),
					slog.Int("attempt", attempt+1),
					slog.Duration("backoff", backoff),
				)
				select {
				case <-bgCtx.Done():
					return
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, supervisorMaxBackoff)
			}
		}()
	}

	effCfg := c.CfgStore.Load()
	startWorker("runtime_metrics", c.RuntimeMetrics.Run)
	startWorker("worker_heartbeat", func(ctx context.Context) error {
		return c.GalleryMaint.RunWorkerHeartbeat(ctx, c.WorkerID)
	})
	// A3/P2-2: one process-level stale-turn sweep replaces the per-stream
	// 30s sweeps (one maintenance query per connected stream before).
	startWorker("agent_stale_sweeper", func(ctx context.Context) error {
		return c.AgentSvc.RunStaleTurnSweeper(ctx)
	})
	if effCfg.DispatcherEnabled("image_unit") {
		startWorker("image_unit", func(ctx context.Context) error {
			return c.ImageJobs.RunImageUnitDispatcher(ctx, c.WorkerID)
		})
	}
	if effCfg.DispatcherEnabled("thumbnail") {
		startWorker("thumbnail", func(ctx context.Context) error {
			return c.GalleryMaint.RunThumbnailDispatcher(ctx, c.WorkerID)
		})
	}
	for _, kind := range []struct {
		name string
		kind string
	}{
		{"gallery_export", galleryjobs.KindExport},
		{"gallery_sync", galleryjobs.KindSync},
		{"gallery_import", galleryjobs.KindImport},
		{"gallery_nodeimage_upload", galleryjobs.KindNodeImageUpload},
		{"gallery_ai_analyze", galleryjobs.KindAIAnalyze},
	} {
		if effCfg.DispatcherEnabled(kind.name) {
			// A2: pair-check enabled dispatchers with their backfilled
			// executors before start; an enabled-but-unregistered runner
			// would otherwise fail at first claim and loop restarts.
			if kind.name == "gallery_ai_analyze" && !c.GalleryJobs.AIAnalyzeRunnerRegistered() {
				c.Logger.Warn("Gallery job dispatcher enabled but its executor is not registered; skipping worker",
					slog.String("kind", kind.kind))
				continue
			}
			k := kind.kind
			startWorker(kind.name, func(ctx context.Context) error {
				return c.GalleryJobs.RunDispatcher(ctx, k, c.WorkerID)
			})
		}
	}
	if effCfg.DispatcherEnabled("gallery_file_gc") {
		startWorker("gallery_file_gc", func(ctx context.Context) error {
			return c.GalleryMaint.RunGalleryFileGC(ctx, c.WorkerID, 300*time.Second)
		})
	}
	if effCfg.DispatcherEnabled("gallery_export_gc") {
		startWorker("gallery_export_gc", func(ctx context.Context) error {
			return c.GalleryMaint.RunGalleryExportGC(ctx, c.WorkerID)
		})
	}
	if effCfg.DispatcherEnabled("gallery_r2_scheduled_sync") {
		startWorker("gallery_r2_scheduled_sync", func(ctx context.Context) error {
			return c.GalleryMaint.RunScheduledR2Sync(ctx, c.WorkerID)
		})
	}
}

// drainStep runs one shutdown phase and records its duration and outcome.
// The boolean is false on failure or timeout so the caller must not close
// resources still used by an undrained writer.
func (c *Container) drainStep(name string, fn func() error, done <-chan struct{}, ctx context.Context) bool {
	started := time.Now()
	if fn != nil {
		if err := fn(); err != nil {
			c.Logger.Warn("Shutdown drain failed",
				slog.String("step", name),
				slog.Duration("elapsed", time.Since(started)),
				slog.String("error", err.Error()))
			return false
		}
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			c.Logger.Warn("Shutdown drain exceeded its budget",
				slog.String("step", name),
				slog.Duration("elapsed", time.Since(started)),
				slog.String("error", ctx.Err().Error()))
			return false
		}
	}
	c.Logger.Info("Shutdown drain finished", slog.String("step", name), slog.Duration("elapsed", time.Since(started)))
	return true
}

// Shutdown drains active admissions, stops background workers, closes shared HTTP pools, and closes owned DB connections.
func (c *Container) Shutdown(ctx context.Context) {
	if c == nil {
		return
	}
	drainOK := true
	recordDrain := func(ok bool) {
		if !ok {
			drainOK = false
		}
	}
	if err := c.AgentSvc.WaitAdmissions(ctx); err != nil {
		drainOK = false
		c.Logger.Warn("Agent turn admissions drain error", slog.String("error", err.Error()))
	}
	c.bgMu.Lock()
	cancel := c.bgCancel
	c.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if err := c.AgentSvc.Shutdown(ctx); err != nil {
		drainOK = false
		c.Logger.Warn("Agent runs shutdown error", slog.String("error", err.Error()))
	}
	// bgWg.Wait() alone can hang shutdown forever if one background task
	// ignores cancellation: bound it by the caller-provided drain budget.
	bgDone := make(chan struct{})
	go func() {
		c.bgWg.Wait()
		close(bgDone)
	}()
	recordDrain(c.drainStep("background_workers", nil, bgDone, ctx))
	// SSE feed edge pollers are not part of bgWg; they observe the same
	// cancellation, so bound their drain before the pool and DB close.
	sseDone := make(chan struct{})
	go func() {
		c.ImageJobs.WaitSSEFeeds()
		c.GalleryJobs.WaitSSEFeeds()
		close(sseDone)
	}()
	recordDrain(c.drainStep("sse_feed_pollers", nil, sseDone, ctx))
	recordDrain(c.drainStep("assistant_slots", func() error {
		c.AssistantSvc.Drain()
		return nil
	}, nil, ctx))
	recordDrain(c.drainStep("vision_previews", func() error {
		return c.VisionPreviews.Drain(ctx)
	}, nil, ctx))
	// One-shot webhooks must be drained before the shared HTTP pool closes.
	recordDrain(c.drainStep("webhooks", func() error {
		c.ImageJobs.DrainWebhooks(ctx)
		return nil
	}, nil, ctx))
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelCleanup()
	recordDrain(c.drainStep("worker_heartbeat_cleanup", func() error {
		if err := c.Coord.DeleteWorkerHeartbeat(cleanupCtx, c.WorkerID); err != nil {
			return err
		}
		return nil
	}, nil, ctx))
	if c.HTTPPool != nil {
		c.HTTPPool.Close()
	}
	c.closeOwnedDB(drainOK)
}

// closeOwnedDB closes SQLite only after every writer-drain phase succeeded.
// On timeout the process may still have active writers; leaving the pools
// open is safer than turning their next write into a closed-database error.
func (c *Container) closeOwnedDB(drainOK bool) {
	if !c.ownsDB || c.DB == nil {
		return
	}
	if !drainOK {
		c.Logger.Warn("Skipping SQLite close because shutdown drain did not complete")
		return
	}
	if err := c.DB.Close(); err != nil {
		c.Logger.Warn("SQLite close error", slog.String("error", err.Error()))
	}
}
