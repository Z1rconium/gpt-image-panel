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
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/turnstile"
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
	db              *db.DB
	httpPool        *httpx.ClientPool
	metrics         *observability.MetricsStore
	turnstileClient *turnstile.Client
	nodeImageClient *nodeimage.Client
}

// WithDB attaches a pre-opened SQLite DB (Container will not close it on Shutdown).
func WithDB(database *db.DB) Option {
	return func(o *options) { o.db = database }
}

// WithHTTPPool attaches a custom outbound HTTP client pool (used in tests).
func WithHTTPPool(pool *httpx.ClientPool) Option {
	return func(o *options) { o.httpPool = pool }
}

// WithMetrics attaches a custom MetricsStore.
func WithMetrics(m *observability.MetricsStore) Option {
	return func(o *options) { o.metrics = m }
}

// WithTurnstileClient injects a custom Turnstile verification client (used in tests).
func WithTurnstileClient(c *turnstile.Client) Option {
	return func(o *options) { o.turnstileClient = c }
}

// WithNodeImageClient injects a custom NodeImage client (used in tests).
func WithNodeImageClient(c *nodeimage.Client) Option {
	return func(o *options) { o.nodeImageClient = c }
}

// Container owns the runtime graph of stores, shared transports, domain services, and background workers.
type Container struct {
	CfgStore *config.Store
	Logger   *slog.Logger

	DB              *db.DB
	Metrics         *observability.MetricsStore
	Reloader        *db.OverallConfigReloader
	HTTPPool        *httpx.ClientPool
	WorkerID        string
	Topology        *ssefeed.InstanceTopology
	SSELimiter      *ssefeed.Limiter
	TurnstileClient *turnstile.Client
	NodeImageClient *nodeimage.Client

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

	pool := o.httpPool
	if pool == nil {
		pool = httpx.NewClientPool(cfg)
	}

	coordStore := coordination.NewStore(database)
	galStore := gallerystore.NewStore(database)
	snipStore := snippetsstore.NewStore(database)
	setStore := settingsstore.NewStore(database, cfgStore)
	thumbStore := thumbnails.NewStore(database, cfgStore)
	ijStore := ijstore.NewStore(database, metrics)
	agStore := agentstore.NewStore(database, cfgStore)

	reloader := db.NewOverallConfigReloader(database, cfg, cfgStore)
	rmService := runtimemetrics.New(cfgStore, reloader, database, coordStore, metrics, logger)
	workerID := rmService.WorkerID()

	topology := ssefeed.NewInstanceTopology(workerID, ssefeed.DefaultPeerHeartbeatWindow)
	sseLimiter := ssefeed.NewLimiter(cfgStore, coordStore, metrics)
	rmService.SetTopologyRefresh(func(c context.Context) bool {
		single, _ := topology.Refresh(c, coordStore, time.Now().UTC())
		return single
	})

	var maintService *gallerymaintenance.Service
	jobOpts := []galleryjobs.Option{
		galleryjobs.WithSSELimiter(sseLimiter),
		galleryjobs.WithTopology(topology),
		galleryjobs.WithKickThumbnail(func() {
			if maintService != nil {
				maintService.KickThumbnail()
			}
		}),
	}
	if o.nodeImageClient != nil {
		jobOpts = append(jobOpts, galleryjobs.WithNodeImageClient(o.nodeImageClient))
	}
	jobsService := galleryjobs.NewService(cfgStore, coordStore, galStore, setStore, metrics, logger, jobOpts...)
	maintService = gallerymaintenance.NewService(
		cfgStore, coordStore, galStore, setStore, thumbStore, jobsService, metrics, logger,
		gallerymaintenance.WithTopology(topology),
	)

	imageJobsService := imagejobs.NewService(imagejobs.Dependencies{
		CfgStore:      cfgStore,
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

	visionPreviews := visionpreviews.NewService(cfgStore, metrics)
	rmService.SetVisionPreviewGauges(visionPreviews.Gauges)
	reloader.OnChange(func(*config.Config) {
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

	accessService := accesssvc.NewService(cfgStore, coordStore, o.turnstileClient)

	return &Container{
		CfgStore:        cfgStore,
		Logger:          logger,
		DB:              database,
		Metrics:         metrics,
		Reloader:        reloader,
		HTTPPool:        pool,
		WorkerID:        workerID,
		Topology:        topology,
		SSELimiter:      sseLimiter,
		TurnstileClient: o.turnstileClient,
		NodeImageClient: o.nodeImageClient,
		Coord:           coordStore,
		Gallery:         galStore,
		Snippets:        snipStore,
		Settings:        setStore,
		Thumbnails:      thumbStore,
		ImageJobsStore:  ijStore,
		AgentStore:      agStore,
		RuntimeMetrics:  rmService,
		GalleryJobs:     jobsService,
		GalleryMaint:    maintService,
		ImageJobs:       imageJobsService,
		VisionPreviews:  visionPreviews,
		SettingsSvc:     settingsService,
		AssistantSvc:    assistantService,
		AgentSvc:        agentService,
		AccessSvc:       accessService,
		ownsDB:          ownsDB,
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

// StartWorkers launches all enabled background dispatchers and maintenance loops.
func (c *Container) StartWorkers() {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	if c.bgCancel != nil {
		return
	}
	bgCtx, cancel := context.WithCancel(context.Background())
	c.bgCancel = cancel

	startWorker := func(name string, fn func(context.Context) error) {
		c.bgWg.Add(1)
		go func() {
			defer c.bgWg.Done()
			if err := fn(bgCtx); err != nil && !errors.Is(err, context.Canceled) {
				c.Logger.Warn("Background worker stopped with error", slog.String("worker", name), slog.String("error", err.Error()))
			}
		}()
	}

	effCfg := c.CfgStore.Load()
	startWorker("runtime_metrics", c.RuntimeMetrics.Run)
	startWorker("worker_heartbeat", func(ctx context.Context) error {
		return c.GalleryMaint.RunWorkerHeartbeat(ctx, c.WorkerID)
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

// Shutdown drains active admissions, stops background workers, closes shared HTTP pools, and closes owned DB connections.
func (c *Container) Shutdown(ctx context.Context) {
	if c == nil {
		return
	}
	if err := c.AgentSvc.WaitAdmissions(ctx); err != nil {
		c.Logger.Warn("Agent turn admissions drain error", slog.String("error", err.Error()))
	}
	c.bgMu.Lock()
	cancel := c.bgCancel
	c.bgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if err := c.AgentSvc.Shutdown(ctx); err != nil {
		c.Logger.Warn("Agent runs shutdown error", slog.String("error", err.Error()))
	}
	c.bgWg.Wait()
	c.AssistantSvc.Drain()
	if err := c.VisionPreviews.Drain(ctx); err != nil {
		c.Logger.Warn("Vision preview drain error", slog.String("error", err.Error()))
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelCleanup()
	if err := c.Coord.DeleteWorkerHeartbeat(cleanupCtx, c.WorkerID); err != nil {
		c.Logger.Warn("Worker heartbeat cleanup failed", slog.String("error", err.Error()))
	}
	if c.HTTPPool != nil {
		c.HTTPPool.Close()
	}
	if c.ownsDB && c.DB != nil {
		if err := c.DB.Close(); err != nil {
			c.Logger.Warn("SQLite close error", slog.String("error", err.Error()))
		}
	}
}
