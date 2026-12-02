package runtimemetrics

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"reflect"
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
	baseCfg  *config.Config
	db       *db.DB
	coord    *coordination.Store
	metrics  *observability.MetricsStore
	logger   *slog.Logger

	mu                  sync.RWMutex
	queueMetrics        coordination.ImageQueueRuntimeMetrics
	coordMetrics        coordination.RuntimeCoordinationMetrics
	resourceGauges      map[string]float64
	visionPreviewGauges func() map[string]float64
	inMemorySSECount    func() int
	topologyRefresh     func(context.Context) bool
}

// SetVisionPreviewGauges attaches an optional provider for vision_preview.* gauges.
func (s *Service) SetVisionPreviewGauges(fn func() map[string]float64) {
	s.mu.Lock()
	s.visionPreviewGauges = fn
	s.mu.Unlock()
}

// SetInMemorySSECount attaches an optional provider for active in-memory SSE slot count.
func (s *Service) SetInMemorySSECount(fn func() int) {
	s.mu.Lock()
	s.inMemorySSECount = fn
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
	baseCfg *config.Config,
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
		baseCfg:        baseCfg.Clone(),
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
	return map[string]float64{
		"process.rss_peak_bytes": float64(rssPeak),
		"event_loop.lag_last_ms": 0.0,
	}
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

// ReloadOverallConfig reads overall_config_values from SQLite and updates cfgStore if changed.
func (s *Service) ReloadOverallConfig(ctx context.Context, includeRestartRequired bool) error {
	rows, err := s.db.ListOverallConfigValues(ctx)
	if err != nil {
		return err
	}
	updated := config.ApplyOverallConfigRows(s.baseCfg, rows, includeRestartRequired, false, os.Getenv)
	cur := s.cfgStore.Load()
	if !reflect.DeepEqual(cur, updated) {
		s.cfgStore.Swap(updated)
	}
	return nil
}

// RefreshOnce performs one metrics snapshot publication, overall_config reload, and PRAGMA optimize check.
func (s *Service) RefreshOnce(ctx context.Context) error {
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
	inMemSSEFn := s.inMemorySSECount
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
	if inMemSSEFn != nil {
		coordRes.Gauges["sse.active_connections"] += float64(inMemSSEFn())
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

	if err := s.ReloadOverallConfig(ctx, false); err != nil && s.logger != nil {
		s.logger.Warn("Overall config hot-reload failed", slog.String("error", err.Error()))
	}

	ranOpt, err := s.db.OptimizeIfDue(ctx)
	if err == nil && ranOpt {
		s.metrics.Increment("sqlite.optimize", 1)
	}
	return nil
}

// Run periodically executes RefreshOnce until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	interval := time.Duration(max(1.0, s.cfgStore.Load().RuntimeMetricsRefreshSeconds) * float64(time.Second))
	ticker := time.NewTicker(interval)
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
