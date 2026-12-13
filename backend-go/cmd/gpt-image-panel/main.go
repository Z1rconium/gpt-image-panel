package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/frontendembed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/gateway"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/routers"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/app"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/logging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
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

	initCtx, cancelInit := context.WithTimeout(context.Background(), 20*time.Second)
	container, err := app.New(initCtx, cfgStore, logger)
	if err != nil {
		cancelInit()
		return err
	}

	// app.New projects persisted config before constructing pools; this retry
	// only matters when that first in-container load failed (pre-freeze then,
	// hot-only reload otherwise).
	if err := container.Reloader.Reload(initCtx, true); err != nil {
		logger.Warn("Initial overall_config_values load failed", slog.String("error", err.Error()))
	}

	effCfg := cfgStore.Load()
	if err := effCfg.ValidateStartup(); err != nil {
		cancelInit()
		container.Shutdown(context.Background())
		return err
	}
	if effCfg.AllowUnauthenticated && effCfg.AccessKey == "" {
		logger.Error("SECURITY: ALLOW_UNAUTHENTICATED=true and ACCESS_KEY is unset. All non-health API routes are running without authentication. Set ACCESS_KEY and restart, or keep this deployment isolated from untrusted networks.")
	}

	container.StartupMaintenance(initCtx)
	cancelInit()

	gw := gateway.New(
		container,
		gateway.WithStaticOptions(routers.WithEmbeddedFS(frontendembed.FS)),
	)
	listenAddr := net.JoinHostPort(effCfg.GranianHost, strconv.Itoa(effCfg.GranianPort))
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		container.Shutdown(context.Background())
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
		slog.String("worker_id", container.WorkerID),
	)

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSig()

	g, gCtx := errgroup.WithContext(sigCtx)
	g.Go(func() error {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})

	container.StartWorkers()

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
		container.Shutdown(drainCtx)
		return nil
	})

	return g.Wait()
}
