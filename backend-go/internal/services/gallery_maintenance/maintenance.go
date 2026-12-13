package gallerymaintenance

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/claimloop"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/leaserenewal"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/thumbnails"
)

const (
	thumbnailDispatchInterval    = 1 * time.Second
	thumbnailMaxIdleBackoff      = 5 * time.Second
	galleryFileGCInterval        = 300 * time.Second
	exportJobGCInterval          = 300 * time.Second
	backgroundTaskLeaseDuration  = 120 * time.Second
	scheduledR2DisabledPollDelay = 60 * time.Second
	backgroundErrBackoffInitial  = 5 * time.Second
	backgroundErrBackoffMax      = 60 * time.Second
	workerHeartbeatInterval      = 15 * time.Second
)

// Service coordinates leased background maintenance dispatchers:
// thumbnail rendering, gallery file GC, export/job GC, scheduled R2 sync, and worker heartbeats.
type Service struct {
	cfgStore   *config.Store
	coord      *coordination.Store
	gallery    *gallerystore.Store
	settings   *settingsstore.Store
	thumbs     *thumbnails.Store
	jobs       *galleryjobs.Service
	metrics    *observability.MetricsStore
	logger     *slog.Logger
	thumbKick  chan struct{}
	fileGCKick chan struct{}
	nowFn      func() time.Time
	svgRunner  imaging.SVGSubprocessFunc
	topology   *ssefeed.InstanceTopology
	// gcScanStartHook, when non-nil, runs at the top of the GC scan goroutine.
	// Test seam used to hold a cycle mid-flight; production leaves it nil.
	gcScanStartHook func()
}

// Option customizes maintenance Service construction.
type Option func(*Service)

// WithTopology attaches instance topology used to fast-path single-instance CPU slot gating.
func WithTopology(topology *ssefeed.InstanceTopology) Option {
	return func(s *Service) { s.topology = topology }
}

// NewService constructs a gallerymaintenance.Service.
func NewService(
	cfgStore *config.Store,
	coord *coordination.Store,
	gallery *gallerystore.Store,
	settings *settingsstore.Store,
	thumbs *thumbnails.Store,
	jobs *galleryjobs.Service,
	metrics *observability.MetricsStore,
	logger *slog.Logger,
	opts ...Option,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		cfgStore:   cfgStore,
		coord:      coord,
		gallery:    gallery,
		settings:   settings,
		thumbs:     thumbs,
		jobs:       jobs,
		metrics:    metrics,
		logger:     logger,
		thumbKick:  make(chan struct{}, 1),
		fileGCKick: make(chan struct{}, 1),
		nowFn:      func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) now() time.Time {
	return s.nowFn().UTC()
}

// KickThumbnail wakes the thumbnail dispatcher loop.
func (s *Service) KickThumbnail() {
	select {
	case s.thumbKick <- struct{}{}:
	default:
	}
}

// KickFileGC wakes the gallery orphan-file GC loop.
func (s *Service) KickFileGC() {
	select {
	case s.fileGCKick <- struct{}{}:
	default:
	}
}

func (s *Service) redactError(err error) string {
	if err == nil {
		return ""
	}
	var vals []string
	if cfg := s.cfgStore.Load(); cfg != nil {
		vals = cfg.ActiveSecretValues()
	}
	return redaction.RedactSensitiveText(err.Error(), vals...)
}

func nextErrorBackoff(prev time.Duration) time.Duration {
	if prev <= 0 {
		return backgroundErrBackoffInitial
	}
	return min(backgroundErrBackoffMax, prev*2)
}

// RunThumbnailDispatcher processes queued/expired thumbnail_jobs until ctx is cancelled.
func (s *Service) RunThumbnailDispatcher(ctx context.Context, workerID string) error {
	s.logger.Info("Thumbnail dispatcher started", slog.String("worker_id", workerID))
	leaseDur := time.Duration(thumbnails.DefaultLeaseSeconds) * time.Second

	return claimloop.Run[thumbnails.ThumbnailJob](ctx, claimloop.Config[thumbnails.ThumbnailJob]{
		Name:         "thumbnail",
		IdleInterval: thumbnailDispatchInterval,
		MaxBackoff:   thumbnailMaxIdleBackoff,
		KickCh:       s.thumbKick,
		Logger:       s.logger,
		RunningLimit: func() int {
			cfg := s.cfgStore.Load()
			if cfg == nil {
				return 1
			}
			return max(1, cfg.ThumbnailCPUConcurrency)
		},
		PrecheckFn: func(c context.Context) (bool, error) {
			return s.thumbs.HasClaimableJob(c, s.now())
		},
		ClaimFn: func(c context.Context) (*thumbnails.ThumbnailJob, error) {
			owner := fmt.Sprintf("thumbnail:%s:%s", workerID, utils.NewCorrelationID())
			now := s.now()
			job, err := s.thumbs.ClaimNextJob(c, owner, now.Add(leaseDur), now)
			if err != nil || job == nil {
				return nil, err
			}
			job.LeaseOwner = &owner
			return job, nil
		},
		BatchClaimFn: func(c context.Context, n int) ([]*thumbnails.ThumbnailJob, error) {
			ownerPrefix := fmt.Sprintf("thumbnail:%s:%s", workerID, utils.NewCorrelationID())
			now := s.now()
			return s.thumbs.ClaimJobs(c, ownerPrefix, n, now.Add(leaseDur), now)
		},
		RunFn: func(runCtx context.Context, job *thumbnails.ThumbnailJob) error {
			owner := ""
			if job.LeaseOwner != nil {
				owner = *job.LeaseOwner
			}
			return s.processThumbnailJob(runCtx, job.Filename, owner)
		},
	})
}

func (s *Service) acquireThumbnailCPUSlot(ctx context.Context, owner string, concurrency int) (string, error) {
	slotDur := time.Duration(thumbnails.DefaultCPUSlotLeaseSeconds) * time.Second
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		now := s.now()
		slotName, err := s.coord.AcquireBackgroundSlot(ctx, "thumbnail_cpu", owner, concurrency, now.Add(slotDur), now)
		if err != nil {
			return "", err
		}
		if slotName != "" {
			return slotName, nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Service) processThumbnailJob(ctx context.Context, filename, owner string) error {
	cfg := s.cfgStore.Load()
	failJob := func(msg string) {
		_, _ = s.thumbs.FailJob(context.Background(), filename, owner, msg, thumbnails.DefaultMaxAttempts, s.now())
	}
	completeJob := func() {
		_, _ = s.thumbs.CompleteJob(context.Background(), filename, owner)
	}

	imgPath, safeOK, imgRegular := media.SafeImageFileForConfig(cfg, filename)
	thumbName, thumbOK := media.ThumbnailFilenameForImage(filename)
	if !safeOK || !thumbOK {
		completeJob()
		return nil
	}
	completeWithThumb := func() error {
		_, err := s.thumbs.CompleteJobWithThumbnail(context.Background(), filename, owner, thumbName)
		return err
	}
	thumbPath, thumbPathOK, thumbRegular := media.SafeThumbnailPathForConfig(cfg, thumbName)
	if thumbPathOK && thumbRegular {
		_ = completeWithThumb()
		return nil
	}
	referenced, err := s.gallery.IsGalleryFilenameReferenced(ctx, filename)
	if err != nil {
		failJob(s.redactError(err))
		return nil
	}
	if !referenced {
		completeJob()
		return nil
	}
	if !imgRegular {
		completeJob()
		return nil
	}
	stat1, err := os.Stat(imgPath)
	if err != nil || !stat1.Mode().IsRegular() {
		completeJob()
		return nil
	}

	// In single-instance deployments claimloop's RunningLimit already caps concurrent
	// thumbnail workers in-process, avoiding extra SQLite background_leases transactions.
	if s.topology == nil || !s.topology.IsSingleInstance() {
		conc := max(1, cfg.ThumbnailCPUConcurrency)
		slotName, err := s.acquireThumbnailCPUSlot(ctx, owner, conc)
		if err != nil || slotName == "" {
			failJob("thumbnail CPU slot cancelled")
			return nil
		}
		defer func() {
			_, _ = s.coord.ReleaseBackgroundSlot(context.Background(), slotName, owner, s.now())
		}()

		if thumbPathOK {
			if thumbInfo, tErr := os.Stat(thumbPath); tErr == nil && thumbInfo.Mode().IsRegular() {
				_ = completeWithThumb()
				return nil
			}
		}
	}

	maxBytes := int64(max(1, cfg.MaxFileSizeMB)) * 1024 * 1024
	maxPixels := int64(cfg.MaxImagePixels)
	maxSide := max(16, cfg.ThumbnailMaxSide)

	var webpBytes []byte
	if strings.EqualFold(filepath.Ext(filename), ".svg") {
		raw, rErr := readFileBounded(imgPath, maxBytes)
		if rErr != nil {
			failJob(s.redactError(rErr))
			return nil
		}
		webpBytes, err = imaging.RenderSVGThumbnailSandboxed(ctx, raw, maxSide, int(maxBytes), maxPixels, s.svgRunner)
	} else {
		webpBytes, _, _, _, err = imaging.RenderThumbnailWebPFromFile(imgPath, maxSide, maxBytes, maxPixels)
	}
	if err != nil {
		failJob(s.redactError(err))
		return nil
	}
	if len(webpBytes) == 0 {
		failJob("thumbnail generation returned no bytes")
		return nil
	}

	if thumbPathOK {
		if thumbInfo, tErr := os.Stat(thumbPath); tErr == nil && thumbInfo.Mode().IsRegular() {
			_ = completeWithThumb()
			return nil
		}
	}

	// Re-stat source file to guard against concurrent image replacement mid-render.
	stat2, err := os.Stat(imgPath)
	if err != nil || !stat2.Mode().IsRegular() {
		completeJob()
		return nil
	}
	if stat2.Size() != stat1.Size() || !stat2.ModTime().Equal(stat1.ModTime()) {
		failJob("source image changed during thumbnail generation")
		return nil
	}

	if _, err := thumbnails.WriteThumbnailTempAndPromote(cfg.ThumbnailsDir, thumbName, webpBytes); err != nil {
		failJob(s.redactError(err))
		return nil
	}
	if err := completeWithThumb(); err != nil {
		failJob(s.redactError(err))
		return nil
	}
	return nil
}

func readFileBounded(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("image file exceeds byte limit")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("image file exceeds byte limit")
	}
	return data, nil
}

// RunGalleryFileGC periodically removes unreferenced gallery images/thumbnails and cleans auxiliary SQLite rows.
func (s *Service) RunGalleryFileGC(ctx context.Context, workerID string, initialDelay time.Duration) error {
	leaseName := "gallery_file_gc"
	delay := max(0*time.Second, initialDelay)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-s.fileGCKick:
				timer.Stop()
			case <-timer.C:
			}
		}

		now := s.now()
		acquired, err := s.coord.AcquireBackgroundLease(ctx, leaseName, workerID, now.Add(backgroundTaskLeaseDuration), now, nil)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.logger.Warn("Gallery file GC lease error", slog.String("error", err.Error()))
			delay = galleryFileGCInterval
			continue
		}
		if !acquired {
			delay = galleryFileGCInterval
			continue
		}

		// Cleanup can outlast the 120s lease on large galleries; renew at
		// half-lease intervals so a second worker cannot steal the
		// singleton lease mid-run. The scan runs under a child context with
		// a deletion gate: a lost lease or shutdown stops batching and
		// deletions, and the lease is only released after the scan has
		// fully exited.
		scanCtx, cancelScan := context.WithCancel(ctx)
		var canDelete atomic.Bool
		canDelete.Store(true)
		gcDone := make(chan struct{}, 1)
		go func() {
			defer func() { gcDone <- struct{}{} }()
			if s.gcScanStartHook != nil {
				s.gcScanStartHook()
			}
			stats, err := s.gallery.CleanupOrphanGalleryFilesWithGate(scanCtx, gallerystore.DefaultOrphanFileTTLSeconds, gallerystore.DefaultOrphanGCBatchSize, s.now(), canDelete.Load)
			if err != nil {
				s.logger.Warn("Gallery file GC error", slog.String("error", err.Error()))
			} else if stats.RemovedImages > 0 || stats.RemovedThumbnails > 0 || stats.Failed > 0 {
				if s.metrics != nil {
					s.metrics.Increment("gallery.file_gc_runs", 1)
				}
			}
			_, _ = s.coord.CleanupAuxiliaryState(ctx, s.now())
		}()
		halfLease := max(time.Second, backgroundTaskLeaseDuration/2)
	renewLoop:
		for {
			timer := time.NewTimer(halfLease)
			select {
			case <-ctx.Done():
				timer.Stop()
				break renewLoop
			case <-gcDone:
				timer.Stop()
				break renewLoop
			case <-timer.C:
			}
			rnow := s.now()
			renewed, rerr := s.coord.AcquireBackgroundLease(ctx, leaseName, workerID, rnow.Add(backgroundTaskLeaseDuration), rnow, nil)
			if rerr != nil {
				// Renewal failed, so ownership is uncertain: stop deleting
				// and batching instead of continuing mid-run.
				s.logger.Warn("Gallery file GC lease renewal error", slog.String("error", rerr.Error()))
				break renewLoop
			} else if !renewed {
				s.logger.Warn("Gallery file GC lease lost mid-run; stopping deletions")
				break renewLoop
			}
		}
		// Close the deletion gate first so an in-flight batch stops deleting
		// immediately, then cancel the scan and wait for it to exit before
		// releasing ownership.
		canDelete.Store(false)
		cancelScan()
		<-gcDone
		_, _ = s.coord.ReleaseBackgroundLease(context.Background(), leaseName, workerID, s.now())
		delay = galleryFileGCInterval
	}
}

// CleanupStaleExportFilesOnce cleans orphan export ZIP files at startup while preserving active DB job files.
func (s *Service) CleanupStaleExportFilesOnce(ctx context.Context) error {
	cfg := s.cfgStore.Load()
	exportsDir := galleryjobs.TrustedJobDir(cfg, galleryjobs.KindExport)
	if _, err := os.Stat(exportsDir); err != nil {
		return nil
	}
	knownIDs, err := s.coord.ListGalleryJobIDsWithFiles(ctx, galleryjobs.KindExport)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(exportsDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".zip") {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if !knownIDs[stem] {
			_ = os.Remove(filepath.Join(exportsDir, entry.Name()))
			s.logger.Info("GC removed orphan export file", slog.String("filename", entry.Name()))
		}
	}
	return nil
}

// CleanupOrphanMasksOnce removes unreferenced .png mask/markup files in MASKS_DIR at startup.
func (s *Service) CleanupOrphanMasksOnce(ctx context.Context, listKnownStems func(context.Context) (map[string]bool, error)) error {
	cfg := s.cfgStore.Load()
	if cfg == nil || strings.TrimSpace(cfg.MasksDir) == "" || listKnownStems == nil {
		return nil
	}
	if _, err := os.Stat(cfg.MasksDir); err != nil {
		return nil
	}
	knownStems, err := listKnownStems(ctx)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(cfg.MasksDir)
	if err != nil {
		return err
	}
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".png") {
			continue
		}
		stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if !knownStems[stem] {
			if err := os.Remove(filepath.Join(cfg.MasksDir, entry.Name())); err == nil {
				removed++
			}
		}
	}
	if removed > 0 {
		s.logger.Info("Removed orphan mask files", slog.Int("count", removed))
	}
	return nil
}

// CleanupGalleryJobsOnce runs one pass of stale gallery job + expired slot + orphan ZIP cleanup.
func (s *Service) CleanupGalleryJobsOnce(ctx context.Context) error {
	cfg := s.cfgStore.Load()
	now := s.now()

	var totalRemoved int
	for kind, desc := range galleryjobs.JobKinds {
		statuses := make([]string, 0, len(desc.TerminalStatuses))
		for st := range desc.TerminalStatuses {
			statuses = append(statuses, st)
		}
		removed, err := s.coord.CleanupStaleGalleryJobs(ctx, kind, desc.TTLSeconds, statuses, now)
		if err != nil {
			return err
		}
		totalRemoved += len(removed)
		if kind == galleryjobs.KindExport || kind == galleryjobs.KindImport {
			for _, j := range removed {
				if j.Path != nil && *j.Path != "" {
					galleryjobs.UnlinkTrustedJobPath(cfg, *j.Path, kind, j.JobID, s.logger)
				}
			}
		}
	}
	_, _ = s.coord.CleanupStaleGalleryJobs(ctx, galleryjobs.KindSelectionToken, galleryjobs.SelectionTokenTTLSeconds, []string{"success", "error"}, now)
	expiredDirect, err := s.coord.CleanupExpiredGalleryJobs(ctx, galleryjobs.KindExportDirect, now)
	if err != nil {
		return err
	}
	if err := s.CleanupStaleExportFilesOnce(ctx); err != nil {
		return err
	}
	if totalRemoved > 0 || len(expiredDirect) > 0 {
		s.logger.Info("Gallery job GC pass completed",
			slog.Int("stale_jobs", totalRemoved),
			slog.Int("expired_direct_slots", len(expiredDirect)),
		)
	}
	return nil
}

// RunGalleryExportGC periodically cleans completed/stale gallery jobs, expired direct slots, and orphan export ZIPs.
func (s *Service) RunGalleryExportGC(ctx context.Context, workerID string) error {
	leaseName := "gallery_export_gc"
	var errBackoff time.Duration
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := s.now()
		acquired, err := s.coord.AcquireBackgroundLease(ctx, leaseName, workerID, now.Add(backgroundTaskLeaseDuration), now, nil)
		if err != nil || !acquired {
			if err != nil {
				errBackoff = nextErrorBackoff(errBackoff)
				sleepCtx(ctx, errBackoff)
			} else {
				errBackoff = 0
				sleepCtx(ctx, exportJobGCInterval)
			}
			continue
		}

		stillLeader, sleepErr := leaserenewal.SleepWhileRenewingBackgroundLease(ctx, s.coord, leaseName, workerID, backgroundTaskLeaseDuration, exportJobGCInterval)
		if sleepErr != nil {
			_, _ = s.coord.ReleaseBackgroundLease(context.Background(), leaseName, workerID, s.now())
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errBackoff = nextErrorBackoff(errBackoff)
			sleepCtx(ctx, errBackoff)
			continue
		}
		if stillLeader {
			if gcErr := s.CleanupGalleryJobsOnce(ctx); gcErr != nil {
				_, _ = s.coord.ReleaseBackgroundLease(context.Background(), leaseName, workerID, s.now())
				errBackoff = nextErrorBackoff(errBackoff)
				sleepCtx(ctx, errBackoff)
				continue
			}
		}
		_, _ = s.coord.ReleaseBackgroundLease(context.Background(), leaseName, workerID, s.now())
		errBackoff = 0
	}
}

func (s *Service) scheduledR2Delay(ctx context.Context) time.Duration {
	cfg := s.cfgStore.Load()
	rawSettings, err := s.settings.LoadR2BackupSettings(ctx)
	if err != nil {
		return scheduledR2DisabledPollDelay
	}
	hours := rawSettings.SyncIntervalHours
	if hours <= 0 {
		return scheduledR2DisabledPollDelay
	}
	eff, err := r2.ResolveBackupSettings(ctx, cfg, rawSettings, true, true, nil)
	if err != nil || !eff.Enabled {
		return scheduledR2DisabledPollDelay
	}
	return time.Duration(hours) * time.Hour
}

// RunScheduledR2Sync runs periodic R2 sync reservations under the gallery_r2_scheduled_sync lease.
func (s *Service) RunScheduledR2Sync(ctx context.Context, workerID string) error {
	leaseName := "gallery_r2_scheduled_sync"
	var errBackoff time.Duration
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := s.now()
		acquired, err := s.coord.AcquireBackgroundLease(ctx, leaseName, workerID, now.Add(backgroundTaskLeaseDuration), now, nil)
		if err != nil || !acquired {
			if err != nil {
				errBackoff = nextErrorBackoff(errBackoff)
				sleepCtx(ctx, errBackoff)
			} else {
				errBackoff = 0
				sleepCtx(ctx, scheduledR2DisabledPollDelay)
			}
			continue
		}

		delay := s.scheduledR2Delay(ctx)
		stillLeader, sleepErr := leaserenewal.SleepWhileRenewingBackgroundLease(ctx, s.coord, leaseName, workerID, backgroundTaskLeaseDuration, delay)
		if sleepErr != nil {
			_, _ = s.coord.ReleaseBackgroundLease(context.Background(), leaseName, workerID, s.now())
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errBackoff = nextErrorBackoff(errBackoff)
			sleepCtx(ctx, errBackoff)
			continue
		}
		if stillLeader && delay > scheduledR2DisabledPollDelay {
			cfg := s.cfgStore.Load()
			rawSettings, err := s.settings.LoadR2BackupSettings(ctx)
			if err == nil {
				if eff, rErr := r2.ResolveBackupSettings(ctx, cfg, rawSettings, true, true, nil); rErr == nil && eff.Enabled {
					if cnt, cErr := s.gallery.CountGalleryR2SyncRows(ctx, eff.KeyPrefix, false, ""); cErr == nil && cnt > 0 {
						if _, rsvErr := s.jobs.ReserveSyncJob(ctx, cnt, map[string]any{"full_reconcile": false, "dry_run": false}); rsvErr == nil {
							s.jobs.Kick(galleryjobs.KindSync)
						}
					}
				}
			}
		}
		_, _ = s.coord.ReleaseBackgroundLease(context.Background(), leaseName, workerID, s.now())
		errBackoff = 0
	}
}

// RunWorkerHeartbeat writes periodic liveness heartbeats into worker_heartbeats.
//
// A3: this is a pure liveness update — the active-units count is owned by
// the image dispatcher's ~5s heartbeat, which this 15s loop previously
// overwrote with 0 on every tick.
func (s *Service) RunWorkerHeartbeat(ctx context.Context, workerID string) error {
	_ = s.coord.TouchWorkerHeartbeatLiveness(ctx, workerID, s.now())
	ticker := time.NewTicker(workerHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = s.coord.TouchWorkerHeartbeatLiveness(ctx, workerID, s.now())
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
