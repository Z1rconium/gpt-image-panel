package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/frontendembed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/gateway"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/routers"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/logging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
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
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/thumbnails"
)

func main() {
	subcmd := "serve"
	if len(os.Args) > 1 {
		subcmd = os.Args[1]
	}

	switch subcmd {
	case "serve":
		if err := runServe(); err != nil {
			fmt.Fprintf(os.Stderr, "gpt-image-panel serve failed: %v\n", err)
			os.Exit(1)
		}
	case "migrate":
		if err := runMigrate(); err != nil {
			fmt.Fprintf(os.Stderr, "gpt-image-panel migrate failed: %v\n", err)
			os.Exit(1)
		}
	case "healthcheck":
		if err := runHealthcheck(); err != nil {
			fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
			os.Exit(1)
		}
	case "svg-render":
		if err := runSVGRender(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "gpt-image-panel svg-render failed: %v\n", err)
			os.Exit(1)
		}
	case "svg-render-worker":
		if err := runSVGRenderWorker(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "svg-render failed: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q (expected serve, migrate, healthcheck, or svg-render)\n", subcmd)
		os.Exit(2)
	}
}

func setBoundedRlimit(resource int, want uint64) {
	var cur syscall.Rlimit
	if err := syscall.Getrlimit(resource, &cur); err != nil {
		return
	}
	lim := want
	if cur.Max != ^uint64(0) && lim > cur.Max {
		lim = cur.Max
	}
	_ = syscall.Setrlimit(resource, &syscall.Rlimit{Cur: lim, Max: lim})
}

func runSVGRender(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: gpt-image-panel svg-render <width> <height>")
	}
	maxInput := int64(25 * 1024 * 1024)
	if cfg, err := config.LoadFromOS(); err == nil && cfg.MaxFileSizeMB > 0 {
		maxInput = int64(cfg.MaxFileSizeMB) * 1024 * 1024
	}
	return execSVGWorker(
		[]string{"svg-render-worker", args[0], args[1], strconv.FormatInt(maxInput, 10)},
		[]string{"LANG=C.UTF-8", "GOMAXPROCS=1"},
	)
}

func runSVGRenderWorker(args []string) error {
	if len(args) != 3 {
		return errors.New("invalid SVG renderer arguments")
	}
	width, err := strconv.Atoi(args[0])
	if err != nil || width <= 0 || width > 16384 {
		return fmt.Errorf("invalid target width %q", args[0])
	}
	height, err := strconv.Atoi(args[1])
	if err != nil || height <= 0 || height > 16384 {
		return fmt.Errorf("invalid target height %q", args[1])
	}

	setBoundedRlimit(syscall.RLIMIT_CPU, 10)
	setBoundedRlimit(syscall.RLIMIT_FSIZE, 10*1024*1024)

	maxInput, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil || maxInput <= 0 {
		return errors.New("invalid SVG input limit")
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxInput+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxInput {
		return fmt.Errorf("svg stdin exceeds %d bytes", maxInput)
	}
	webpBytes, err := imaging.RenderSVGRasterToWebP(raw, width, height)
	if err != nil {
		return err
	}
	if len(webpBytes) > imaging.MaxSVGRenderOutputBytes {
		return errors.New("SVG renderer output exceeds byte limit")
	}
	_, err = os.Stdout.Write(webpBytes)
	return err
}

func runHealthcheck() error {
	cfg, err := config.LoadFromOS()
	if err != nil {
		return err
	}
	urlStr := fmt.Sprintf("http://127.0.0.1:%d/health", cfg.GranianPort)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(urlStr)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d from %s", resp.StatusCode, urlStr)
	}
	return nil
}

func logGranianCompatibilityWarnings(logger *slog.Logger) {
	if logger == nil {
		return
	}
	gt1, ignored := config.AnalyzeGranianEnv(os.Environ())
	if gt1 {
		logger.Warn("GRANIAN_WORKERS>1 is ignored: Go single-process backend already utilizes all CPU cores")
	}
	if len(ignored) > 0 {
		logger.Warn("Ignoring legacy GRANIAN_* environment variables", slog.String("vars", strings.Join(ignored, ",")))
	}
}

func runMigrate() error {
	cfg, err := config.LoadFromOS()
	if err != nil {
		return err
	}
	cfgStore := config.NewStore(cfg)
	logger, logCloser := logging.Setup(cfg, func() []string {
		return cfgStore.Load().ActiveSecretValues()
	})
	defer func() {
		if logCloser != nil {
			_ = logCloser.Close()
		}
	}()

	if err := db.VerifyStorageWritable(cfg, logger); err != nil {
		return err
	}
	metricsStore := observability.NewMetricsStore(256)
	database, err := db.Open(cfgStore, metricsStore, logger)
	if err != nil {
		return fmt.Errorf("open sqlite database: %w", err)
	}
	defer func() { _ = database.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := database.EnsureSchema(ctx); err != nil {
		return fmt.Errorf("ensure sqlite schema: %w", err)
	}
	if _, scrubbed, err := database.SyncOverallConfigEnvValues(ctx, os.LookupEnv, cfg.AllowPlaintextSecrets, time.Now().UTC()); err != nil {
		return fmt.Errorf("sync overall_config_values: %w", err)
	} else if len(scrubbed) > 0 {
		logger.Warn("Removed legacy plaintext secret overrides from SQLite", slog.String("keys", strings.Join(scrubbed, ",")))
	}
	if err := database.HandshakeSchema(ctx); err != nil {
		return fmt.Errorf("sqlite schema handshake failed: %w", err)
	}
	logger.Info("SQLite schema migration and verification complete", slog.Int("schema_version", db.ExpectedSchemaVersion))
	return nil
}

func runServe() error {
	autoMemLimit, autoMaxProcs := applyContainerRuntimeQuotas(os.LookupEnv, defaultCgroupRoot)

	cfg, err := config.LoadFromOS()
	if err != nil {
		return err
	}

	cfgStore := config.NewStore(cfg)
	logger, logCloser := logging.Setup(cfg, func() []string {
		return cfgStore.Load().ActiveSecretValues()
	})
	defer func() {
		if logCloser != nil {
			_ = logCloser.Close()
		}
	}()

	if autoMemLimit > 0 || autoMaxProcs > 0 {
		logger.Info("Applied container cgroup runtime quotas",
			slog.Int64("gomemlimit_bytes", autoMemLimit),
			slog.Int("gomaxprocs", autoMaxProcs),
		)
	}

	logGranianCompatibilityWarnings(logger)

	var upstreamURL *url.URL
	if cfg.GoUpstreamURL != "" {
		u, err := url.Parse(cfg.GoUpstreamURL)
		if err != nil {
			return fmt.Errorf("invalid GO_UPSTREAM_URL %q: %w", cfg.GoUpstreamURL, err)
		}
		upstreamURL = u
	}

	if err := db.VerifyStorageWritable(cfg, logger); err != nil {
		return err
	}
	metricsStore := observability.NewMetricsStore(2048)
	// The image entry points initialize libvips on first use. Startup is
	// gated on storage and configuration, without loading image codecs.
	database, err := db.Open(cfgStore, metricsStore, logger)
	if err != nil {
		return fmt.Errorf("open sqlite database: %w", err)
	}
	defer func() { _ = database.Close() }()

	initCtx, cancelInit := context.WithTimeout(context.Background(), 20*time.Second)
	if err := database.EnsureSchema(initCtx); err != nil {
		cancelInit()
		return fmt.Errorf("ensure sqlite schema failed: %w", err)
	}
	if err := database.HandshakeSchema(initCtx); err != nil {
		cancelInit()
		return fmt.Errorf("sqlite schema handshake failed: %w", err)
	}
	if _, scrubbed, err := database.SyncOverallConfigEnvValues(initCtx, os.LookupEnv, cfg.AllowPlaintextSecrets, time.Now().UTC()); err != nil {
		cancelInit()
		return fmt.Errorf("sync overall_config_values failed: %w", err)
	} else if len(scrubbed) > 0 {
		logger.Warn("Removed legacy plaintext secret overrides from SQLite; rotate any affected credentials and replace them with environment references",
			slog.String("keys", strings.Join(scrubbed, ",")),
		)
	}

	coordStore := coordination.NewStore(database)
	galStore := gallerystore.NewStore(database)
	setStore := settingsstore.NewStore(database, cfgStore)
	thumbStore := thumbnails.NewStore(database, cfgStore)
	rmService := runtimemetrics.New(cfgStore, cfg, database, coordStore, metricsStore, logger)
	workerID := rmService.WorkerID()

	topology := ssefeed.NewInstanceTopology(workerID, ssefeed.DefaultPeerHeartbeatWindow)
	sseLimiter := ssefeed.NewLimiter(cfgStore, coordStore, metricsStore)
	rmService.SetTopologyRefresh(func(c context.Context) bool {
		single, _ := topology.Refresh(c, coordStore, time.Now().UTC())
		return single
	})

	var maintService *gallerymaintenance.Service
	jobsService := galleryjobs.NewService(
		cfgStore, coordStore, galStore, setStore, metricsStore, logger,
		galleryjobs.WithSSELimiter(sseLimiter),
		galleryjobs.WithTopology(topology),
		galleryjobs.WithKickThumbnail(func() {
			if maintService != nil {
				maintService.KickThumbnail()
			}
		}),
	)
	maintService = gallerymaintenance.NewService(cfgStore, coordStore, galStore, setStore, thumbStore, jobsService, metricsStore, logger)
	imageJobsStore := ijstore.NewStore(database, metricsStore)
	imageJobsService := imagejobs.NewService(imagejobs.Dependencies{
		CfgStore:      cfgStore,
		DB:            database,
		Store:         imageJobsStore,
		Gallery:       galStore,
		Settings:      setStore,
		Coord:         coordStore,
		Metrics:       metricsStore,
		SSELimiter:    sseLimiter,
		Topology:      topology,
		Logger:        logger,
		KickThumbnail: func() { maintService.KickThumbnail() },
	})
	visionPreviews := visionpreviews.NewService(cfgStore, metricsStore)
	rmService.SetVisionPreviewGauges(visionPreviews.Gauges)
	settingsService := settingssvc.NewService(
		cfgStore,
		database,
		setStore,
		settingssvc.WithReloadOverallConfig(func(ctx context.Context, includeRestartRequired bool) error {
			if err := rmService.ReloadOverallConfig(ctx, includeRestartRequired); err != nil {
				return err
			}
			visionPreviews.ClearCache()
			return nil
		}),
	)
	assistantService := assistantsvc.NewService(
		cfgStore,
		coordStore,
		setStore,
		galStore,
		imageJobsStore,
		jobsService,
		visionPreviews,
		metricsStore,
		assistantsvc.WithLogger(logger),
	)
	jobsService.SetAIAnalyzeRunner(assistantService.RunAIAnalyzeJob)
	agentStore := agentstore.NewStore(database, cfgStore)
	agentService := agentsvc.NewService(
		cfgStore,
		coordStore,
		agentStore,
		galStore,
		imageJobsService,
		assistantService,
		visionPreviews,
		metricsStore,
		agentsvc.WithLogger(logger),
		agentsvc.WithWorkerID(workerID),
		agentsvc.WithSSELimiter(sseLimiter),
		agentsvc.WithTopology(topology),
	)

	if err := rmService.ReloadOverallConfig(initCtx, true); err != nil {
		logger.Warn("Initial overall_config_values load failed", slog.String("error", err.Error()))
	}

	effCfg := cfgStore.Load()
	if err := effCfg.ValidateStartup(); err != nil {
		cancelInit()
		return err
	}
	if effCfg.AllowUnauthenticated && effCfg.AccessKey == "" {
		logger.Error("SECURITY: ALLOW_UNAUTHENTICATED=true and ACCESS_KEY is unset. All non-health API routes are running without authentication. Set ACCESS_KEY and restart, or keep this deployment isolated from untrusted networks.")
	}

	maintOwner := "startup-maintenance:" + workerID
	ttl := 600 * time.Second
	now := time.Now().UTC()
	_ = coordStore.TouchWorkerHeartbeat(initCtx, workerID, 0, now)
	_, _ = topology.Refresh(initCtx, coordStore, now)
	if acquired, lErr := coordStore.AcquireBackgroundLease(initCtx, "startup_maintenance", maintOwner, now.Add(300*time.Second), now, &ttl); lErr == nil && acquired {
		if err := maintService.CleanupStaleExportFilesOnce(initCtx); err != nil {
			logger.Warn("Initial stale export file cleanup failed", slog.String("error", err.Error()))
		}
		if err := imageJobsService.CleanupStaleEditSources(initCtx); err != nil {
			logger.Warn("Initial stale edit source cleanup failed", slog.String("error", err.Error()))
		}
		if err := maintService.CleanupOrphanMasksOnce(initCtx, imageJobsStore.ListPersistedMaskJobStems); err != nil {
			logger.Warn("Initial orphan mask cleanup failed", slog.String("error", err.Error()))
		}
		_, _ = coordStore.CompleteBackgroundLease(initCtx, "startup_maintenance", maintOwner, time.Now().UTC())
	}
	if err := setStore.BackfillDefaultsIfEmpty(initCtx); err != nil {
		logger.Warn("Initial settings backfill failed", slog.String("error", err.Error()))
	}
	if _, err := imageJobsService.ReconcileActiveJobs(initCtx); err != nil {
		logger.Warn("Initial active image jobs reconcile failed", slog.String("error", err.Error()))
	}
	if err := rmService.RefreshOnce(initCtx); err != nil {
		logger.Warn("Initial runtime metrics refresh failed", slog.String("error", err.Error()))
	}
	cancelInit()

	gw := gateway.New(
		cfgStore,
		upstreamURL,
		logger,
		gateway.WithSharedSecret(os.Getenv("GO_GATEWAY_SHARED_SECRET")),
		gateway.WithStaticOptions(routers.WithEmbeddedFS(frontendembed.FS)),
		gateway.WithDB(database),
		gateway.WithMetrics(metricsStore),
		gateway.WithRuntimeMetrics(rmService),
		gateway.WithGalleryJobs(jobsService),
		gateway.WithGalleryMaintenance(maintService),
		gateway.WithImageJobs(imageJobsService),
		gateway.WithSettingsStore(setStore),
		gateway.WithThumbnailsStore(thumbStore),
		gateway.WithVisionPreviews(visionPreviews),
		gateway.WithSettingsService(settingsService),
		gateway.WithAssistantService(assistantService),
		gateway.WithAgentService(agentService),
		gateway.WithSSELimiter(sseLimiter),
		gateway.WithTopology(topology),
	)
	listenAddr := net.JoinHostPort(effCfg.GranianHost, strconv.Itoa(effCfg.GranianPort))
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listenAddr, err)
	}

	streamCtx, stopStreams := context.WithCancel(context.Background())
	defer stopStreams()
	srv := &http.Server{
		Addr: listenAddr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/api/") || !strings.HasSuffix(r.URL.Path, "/events") {
				gw.Handler().ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(streamCtx, cancel)
			defer stop()
			gw.Handler().ServeHTTP(w, r.WithContext(ctx))
		}),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No global WriteTimeout so long-lived SSE streams stay open.
	}
	pprofSrv := startLoopbackPprofServer(effCfg.GoPprofAddr, logger)

	logger.Info("Go backend server listening",
		slog.String("addr", listenAddr),
		slog.String("worker_id", workerID),
	)

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSig()

	g, gCtx := errgroup.WithContext(sigCtx)
	bgCtx, cancelBG := context.WithCancel(context.Background())
	defer cancelBG()
	var bgWg sync.WaitGroup
	startWorker := func(name string, fn func(context.Context) error) {
		bgWg.Add(1)
		g.Go(func() error {
			defer bgWg.Done()
			if err := fn(bgCtx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Warn("Background worker stopped with error", slog.String("worker", name), slog.String("error", err.Error()))
			}
			return nil
		})
	}

	g.Go(func() error {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})

	startWorker("runtime_metrics", rmService.Run)
	startWorker("worker_heartbeat", func(c context.Context) error {
		return maintService.RunWorkerHeartbeat(c, workerID)
	})
	if effCfg.DispatcherEnabled("image_unit") {
		startWorker("image_unit", func(c context.Context) error {
			return imageJobsService.RunImageUnitDispatcher(c, workerID)
		})
	}
	if effCfg.DispatcherEnabled("thumbnail") {
		startWorker("thumbnail", func(c context.Context) error {
			return maintService.RunThumbnailDispatcher(c, workerID)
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
			startWorker(kind.name, func(c context.Context) error {
				return jobsService.RunDispatcher(c, k, workerID)
			})
		}
	}
	if effCfg.DispatcherEnabled("gallery_file_gc") {
		startWorker("gallery_file_gc", func(c context.Context) error {
			return maintService.RunGalleryFileGC(c, workerID, 300*time.Second)
		})
	}
	if effCfg.DispatcherEnabled("gallery_export_gc") {
		startWorker("gallery_export_gc", func(c context.Context) error {
			return maintService.RunGalleryExportGC(c, workerID)
		})
	}
	if effCfg.DispatcherEnabled("gallery_r2_scheduled_sync") {
		startWorker("gallery_r2_scheduled_sync", func(c context.Context) error {
			return maintService.RunScheduledR2Sync(c, workerID)
		})
	}

	g.Go(func() error {
		<-gCtx.Done()
		stopStreams()
		httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelHTTP()
		if err := srv.Shutdown(httpCtx); err != nil {
			logger.Warn("HTTP server drain error", slog.String("error", err.Error()))
			_ = srv.Close()
		}
		if pprofSrv != nil {
			if err := pprofSrv.Shutdown(httpCtx); err != nil {
				logger.Warn("Loopback pprof server drain error", slog.String("error", err.Error()))
				_ = pprofSrv.Close()
			}
		}

		drainCtx, cancelDrain := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelDrain()
		if err := agentService.WaitAdmissions(drainCtx); err != nil {
			logger.Warn("Agent turn admissions drain error", slog.String("error", err.Error()))
		}
		cancelBG()
		if err := agentService.Shutdown(drainCtx); err != nil {
			logger.Warn("Agent runs shutdown error", slog.String("error", err.Error()))
		}
		bgWg.Wait()
		assistantService.Drain()
		if err := visionPreviews.Drain(drainCtx); err != nil {
			logger.Warn("Vision preview drain error", slog.String("error", err.Error()))
		}
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelCleanup()
		if err := coordStore.DeleteWorkerHeartbeat(cleanupCtx, workerID); err != nil {
			logger.Warn("Worker heartbeat cleanup failed", slog.String("error", err.Error()))
		}
		if err := database.Close(); err != nil {
			logger.Warn("SQLite close error", slog.String("error", err.Error()))
		}
		return nil
	})

	return g.Wait()
}
