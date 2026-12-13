package runtimemetrics

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// Service periodically refreshes SQLite coordination metrics, publishes Go's worker
// metric snapshot, synchronizes hot-reloadable overall_config_values, and triggers PRAGMA optimize.
type Service struct {
	workerID string
	cfgStore *config.Store
	reloader *db.OverallConfigReloader
	db       *db.DB
	coord    *coordination.Store
	metrics  *observability.MetricsStore
	logger   *slog.Logger

	mu                  sync.RWMutex
	queueMetrics        coordination.ImageQueueRuntimeMetrics
	coordMetrics        coordination.RuntimeCoordinationMetrics
	resourceGauges      map[string]float64
	visionPreviewGauges func() map[string]float64
	topologyRefresh     func(context.Context) bool
}

// SetVisionPreviewGauges attaches an optional provider for vision_preview.* gauges.
func (s *Service) SetVisionPreviewGauges(fn func() map[string]float64) {
	s.mu.Lock()
	s.visionPreviewGauges = fn
	s.mu.Unlock()
}

// SetTopologyRefresh attaches an optional callback to refresh single-instance topology on metrics ticks.
func (s *Service) SetTopologyRefresh(fn func(context.Context) bool) {
	s.mu.Lock()
	s.topologyRefresh = fn
	s.mu.Unlock()
}

// New constructs a runtime_metrics Service with workerID "go-<host>-<pid>".
func New(
	cfgStore *config.Store,
	reloader *db.OverallConfigReloader,
	database *db.DB,
	coord *coordination.Store,
	metrics *observability.MetricsStore,
	logger *slog.Logger,
) *Service {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	workerID := fmt.Sprintf("go-%s-%d", host, os.Getpid())
	return &Service{
		workerID:       workerID,
		cfgStore:       cfgStore,
		reloader:       reloader,
		db:             database,
		coord:          coord,
		metrics:        metrics,
		logger:         logger,
		resourceGauges: sampleResourceGauges(),
	}
}

// WorkerID returns this Go process's worker identifier.
func (s *Service) WorkerID() string {
	return s.workerID
}

func sampleResourceGauges() map[string]float64 {
	var ru syscall.Rusage
	var rssPeak int64
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		// On Linux ru_maxrss is in KiB.
		rssPeak = int64(ru.Maxrss) * 1024
	}
	gauges := map[string]float64{
		"process.rss_peak_bytes": float64(rssPeak),
		// Kept for compatibility but always 0: the Go event loop has no
		// observable lag; gauge consumers must not read it as a real value.
		"event_loop.lag_last_ms": 0.0,
	}
	// A4: the peak-only view hid sustained retention; current RSS, the Go
	// heap, GC pressure and thread/FD counts separate short spikes from
	// sustained usage. Unavailable gauges are omitted rather than reported
	// as 0.
	if rss := currentRSSBytes(); rss > 0 {
		gauges["process.rss_current_bytes"] = float64(rss)
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	gauges["go.heap_alloc_bytes"] = float64(ms.HeapAlloc)
	gauges["go.heap_objects"] = float64(ms.HeapObjects)
	gauges["go.gc_pause_last_ms"] = gcPauseLastMs(&ms)
	gauges["go.gc_count"] = float64(ms.NumGC)
	gauges["go.goroutines"] = float64(runtime.NumGoroutine())
	if threads := pprof.Lookup("threadcreate"); threads != nil {
		gauges["go.threads"] = float64(threads.Count())
	}
	if fds := countOpenFDs(); fds > 0 {
		gauges["process.fds"] = float64(fds)
	}
	return gauges
}

func gcPauseLastMs(ms *runtime.MemStats) float64 {
	if ms.NumGC == 0 {
		return 0
	}
	return float64(ms.PauseNs[(ms.NumGC+255)%256]) / 1e6
}

// currentRSSBytes reads current resident memory from /proc (Linux); 0 when
// unavailable.
func currentRSSBytes() int64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages <= 0 {
		return 0
	}
	return pages * int64(os.Getpagesize())
}

// countOpenFDs counts /proc/self/fd entries (Linux); 0 when unavailable.
func countOpenFDs() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	// The ReadDir slice itself holds one FD; close enough for a gauge.
	return len(entries)
}

func buildQueueGauges(cfg *config.Config, qm coordination.ImageQueueRuntimeMetrics) map[string]float64 {
	workers := 1
	if cfg.GoPythonSupervise {
		workers = max(1, cfg.GranianWorkers)
	}
	return map[string]float64{
		"image_jobs.active":                     0,
		"image_jobs.active_units":               float64(qm.Running + qm.Queued),
		"image_jobs.queued":                     float64(qm.Queued),
		"image_jobs.running":                    float64(qm.Running),
		"image_jobs.capacity":                   float64(cfg.MaxActiveGenerateJobs + cfg.MaxQueuedGenerateJobs),
		"image_jobs.running_capacity":           float64(cfg.MaxActiveGenerateJobs),
		"image_jobs.queued_capacity":            float64(cfg.MaxQueuedGenerateJobs),
		"image_jobs.upstream_request_capacity":  float64(cfg.MaxActiveGenerateJobs),
		"image_jobs.workers":                    float64(workers),
		"image_jobs.per_worker_capacity":        float64(cfg.PerWorkerGenerateLimit()),
		"image_jobs.tasks":                      0,
		"image_jobs.sse_job_subscribers":        0,
		"image_jobs.sse_jobs_subscribers":       0,
		"edit_sources.pending_bytes":            float64(qm.PendingEditSourceBytes),
		"edit_sources.pending_capacity_bytes":   float64(max(0, cfg.MaxPendingEditSourceMB) * 1024 * 1024),
		"image_jobs.generation.queued.current":  0,
		"image_jobs.generation.running.current": 0,
		"image_jobs.edit.queued.current":        0,
		"image_jobs.edit.running.current":       0,
	}
}

// RefreshOnce performs one bounded metrics pass: queue/coordination snapshot
// publish, overall_config reload, and PRAGMA optimize are independent stages
// (A1) — a failed queue read no longer skips config reloads and maintenance,
// and each failure is reported without stalling the others.
func (s *Service) RefreshOnce(ctx context.Context) error {
	var firstErr error
	if err := s.refreshQueueSnapshot(ctx); err != nil {
		firstErr = err
	}
	if s.reloader != nil {
		if err := s.reloader.Reload(ctx, false); err != nil && s.logger != nil {
			s.logger.Warn("Overall config hot-reload failed", slog.String("error", err.Error()))
		}
	}

	ranOpt, err := s.db.OptimizeIfDue(ctx)
	if err != nil {
		if firstErr == nil {
			firstErr = err
		}
	} else if ranOpt {
		s.metrics.Increment("sqlite.optimize", 1)
	}
	return firstErr
}

// refreshQueueSnapshot collects queue gauges, topology and vision preview
// gauges, and publishes this worker's payload into coordination metrics.
func (s *Service) refreshQueueSnapshot(ctx context.Context) error {
	qm, err := s.coord.GetImageQueueRuntimeMetrics(ctx)
	if err != nil {
		return err
	}
	cfg := s.cfgStore.Load()
	resGauges := sampleResourceGauges()
	gauges := buildQueueGauges(cfg, qm)
	for k, v := range resGauges {
		gauges[k] = v
	}
	s.mu.RLock()
	vpFn := s.visionPreviewGauges
	topoRefreshFn := s.topologyRefresh
	s.mu.RUnlock()
	if vpFn != nil {
		for k, v := range vpFn() {
			gauges[k] = v
		}
	}
	hasTopo := topoRefreshFn != nil
	singleMode := false
	if hasTopo {
		singleMode = topoRefreshFn(ctx)
	}

	snap := s.metrics.Snapshot()
	rates := observability.FailureRates(snap.Counters)
	workerPayload := observability.WorkerMetricsPayload{
		Counters:  snap.Counters,
		Gauges:    gauges,
		Rates:     rates,
		TimingsMs: snap.TimingsMs,
	}
	coordRes, err := s.coord.RefreshRuntimeCoordinationMetrics(ctx, s.workerID, workerPayload, time.Now().UTC())
	if err != nil {
		return err
	}
	if coordRes.Gauges == nil {
		coordRes.Gauges = map[string]float64{}
	}
	if hasTopo {
		if singleMode {
			coordRes.Gauges["sse.single_instance_mode"] = 1
		} else {
			coordRes.Gauges["sse.single_instance_mode"] = 0
		}
	}

	s.mu.Lock()
	s.queueMetrics = qm
	s.coordMetrics = coordRes
	s.resourceGauges = resGauges
	s.mu.Unlock()
	return nil
}

// refreshInterval reads the current refresh interval so hot reloads of
// RUNTIME_METRICS_REFRESH_SECONDS apply to the running loop.
func (s *Service) refreshInterval() time.Duration {
	seconds := 1.0
	if cfg := s.cfgStore.Load(); cfg != nil && cfg.RuntimeMetricsRefreshSeconds > 0 {
		seconds = cfg.RuntimeMetricsRefreshSeconds
	}
	return time.Duration(max(1.0, seconds) * float64(time.Second))
}

// Run periodically executes RefreshOnce until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.refreshInterval())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := s.RefreshOnce(ctx); err != nil {
				s.metrics.Increment("runtime_metrics.refresh_failed", 1)
				if s.logger != nil {
					s.logger.Warn("Runtime metrics refresh failed", slog.String("error", err.Error()))
				}
			}
			// Follow hot-reloaded intervals without restarting the loop.
			if next := s.refreshInterval(); next > 0 {
				ticker.Reset(next)
			}
		}
	}
}

// Snapshot builds the complete /api/metrics JSON & Prometheus snapshot.
func (s *Service) Snapshot(_ context.Context) observability.FullMetricsSnapshot {
	cfg := s.cfgStore.Load()

	s.mu.RLock()
	qm := s.queueMetrics
	cm := s.coordMetrics
	resGauges := maps.Clone(s.resourceGauges)
	vpFn := s.visionPreviewGauges
	s.mu.RUnlock()

	gauges := buildQueueGauges(cfg, qm)
	for k, v := range resGauges {
		gauges[k] = v
	}
	for k, v := range cm.Gauges {
		gauges[k] = v
	}
	if vpFn != nil {
		for k, v := range vpFn() {
			gauges[k] = v
		}
	}

	snap := s.metrics.Snapshot()
	rates := observability.FailureRates(snap.Counters)
	leases := cm.BackgroundLeases
	if leases == nil {
		leases = []observability.BackgroundLease{}
	}

	zero := 0.0
	currentWorker := observability.WorkerSnapshot{
		WorkerID:   s.workerID,
		UpdatedAt:  utils.UTCNow(time.Now().UTC()),
		AgeSeconds: &zero,
		Snapshot: observability.WorkerMetricsPayload{
			Counters:  maps.Clone(snap.Counters),
			Gauges:    maps.Clone(gauges),
			Rates:     maps.Clone(rates),
			TimingsMs: maps.Clone(snap.TimingsMs),
		},
	}

	workers := make([]observability.WorkerSnapshot, 0, 1+len(cm.Workers))
	workers = append(workers, currentWorker)
	for _, w := range cm.Workers {
		if w.WorkerID == s.workerID {
			continue
		}
		workers = append(workers, w)
	}

	return observability.FullMetricsSnapshot{
		Enabled:          true,
		Counters:         snap.Counters,
		TimingsMs:        snap.TimingsMs,
		Gauges:           gauges,
		Rates:            rates,
		WorkerID:         s.workerID,
		BackgroundLeases: leases,
		Workers:          workers,
	}
}
