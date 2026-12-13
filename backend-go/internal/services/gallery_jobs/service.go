package galleryjobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	nodeimageschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/claimloop"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/leaserenewal"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

var slugNonAlnumRe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// Service coordinates gallery background jobs, leases, SSE feeds, selection tokens, and archives.
type Service struct {
	cfgStore     *config.Store
	coord        *coordination.Store
	gallery      *gallerystore.Store
	settings     *settingsstore.Store
	metrics      *observability.MetricsStore
	logger       *slog.Logger
	sseLimit     *ssefeed.Limiter
	topology     *ssefeed.InstanceTopology
	feeds        map[string]*ssefeed.KeyedFeed
	ssePollCtxFn func() context.Context
	kicks        map[string]chan struct{}
	nowFn        func() time.Time

	onKickThumbnail func()
	nodeImageClient *nodeimage.Client
	aiAnalyzeRunner func(context.Context, *coordination.GalleryJob, string) error
	r2ClientFactory func(r2.EffectiveSettings, int) r2.S3Client
}

// Option customizes Service construction.
type Option func(*Service)

// WithKickThumbnail registers a callback invoked after imports commit new images.
func WithKickThumbnail(fn func()) Option {
	return func(s *Service) { s.onKickThumbnail = fn }
}

// WithSSELimiter overrides the SSE slot limiter (for sharing across services).
func WithSSELimiter(lim *ssefeed.Limiter) Option {
	return func(s *Service) {
		if lim != nil {
			s.sseLimit = lim
		}
	}
}

// WithTopology attaches an InstanceTopology tracker to gallery job SSE feeds.
func WithTopology(t *ssefeed.InstanceTopology) Option {
	return func(s *Service) { s.topology = t }
}

// WithSSEPollContext routes the feeds' edge pollers to the app-managed
// background context so they terminate during container shutdown.
func WithSSEPollContext(fn func() context.Context) Option {
	return func(s *Service) { s.ssePollCtxFn = fn }
}

// WaitSSEFeeds blocks until every feed's edge poller has exited.
func (s *Service) WaitSSEFeeds() {
	if s == nil {
		return
	}
	for _, f := range s.feeds {
		f.Wait()
	}
}

// SetAIAnalyzeRunner wires or updates the runner used for KindAIAnalyze jobs.
func (s *Service) SetAIAnalyzeRunner(fn func(context.Context, *coordination.GalleryJob, string) error) {
	s.aiAnalyzeRunner = fn
}

// AIAnalyzeRunnerRegistered reports whether the KindAIAnalyze runner was
// backfilled, so the container can pair enabled dispatchers with their
// executors at startup (A2) instead of failing at first claim.
func (s *Service) AIAnalyzeRunnerRegistered() bool {
	return s.aiAnalyzeRunner != nil
}

// NewService constructs the gallery jobs service and its per-kind SSE feeds.
func NewService(
	cfgStore *config.Store,
	coord *coordination.Store,
	gallery *gallerystore.Store,
	settings *settingsstore.Store,
	metrics *observability.MetricsStore,
	logger *slog.Logger,
	opts ...Option,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		cfgStore:        cfgStore,
		coord:           coord,
		gallery:         gallery,
		settings:        settings,
		metrics:         metrics,
		logger:          logger,
		sseLimit:        ssefeed.NewLimiter(cfgStore, coord, metrics),
		feeds:           make(map[string]*ssefeed.KeyedFeed, len(JobKinds)),
		kicks:           make(map[string]chan struct{}, 5),
		nowFn:           func() time.Time { return time.Now().UTC() },
		nodeImageClient: nodeimage.NewClient("", nil),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	for _, kind := range []string{KindExport, KindSync, KindImport, KindNodeImageUpload, KindAIAnalyze} {
		s.kicks[kind] = make(chan struct{}, 1)
	}
	for kind, desc := range JobKinds {
		k := kind
		d := desc
		s.feeds[k] = ssefeed.NewKeyedFeed(
			"gallery_job_"+k,
			cfgStore,
			metrics,
			logger,
			"gallery_job_sse.polls",
			DispatchInterval,
			func(ctx context.Context, keys []string) (map[string]string, error) {
				return s.coord.GetGalleryJobsUpdatedAtEdges(ctx, k, keys)
			},
			func(ctx context.Context, jobID string) (ssefeed.Event, error) {
				job, err := s.coord.GetGalleryJob(ctx, k, jobID)
				if err != nil {
					return ssefeed.Event{}, err
				}
				if job == nil {
					return ssefeed.Event{Missing: true}, nil
				}
				return ssefeed.Event{
					Event: d.EventName,
					Data:  BuildPayloadForKind(k, job),
				}, nil
			},
			ssefeed.WithPollContext(s.ssePollCtxFn),
		)
		if s.topology != nil {
			s.feeds[k].SetTopology(s.topology)
		}
	}
	return s
}

func (s *Service) now() time.Time {
	return s.nowFn().UTC()
}

// Kick wakes the local dispatcher loop for kind (export, sync, import, nodeimage_upload).
func (s *Service) Kick(kind string) {
	ch, ok := s.kicks[kind]
	if !ok {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// CollectionFilenameSlug builds the ASCII-only Content-Disposition slug for collection exports.
func CollectionFilenameSlug(name string) string {
	slug := slugNonAlnumRe.ReplaceAllString(strings.TrimSpace(name), "-")
	slug = strings.Trim(slug, "-_")
	if len(slug) > 48 {
		slug = slug[:48]
	}
	if slug == "" {
		return "collection"
	}
	return slug
}

// TrustedJobDir returns <DATA_DIR>/imports for import jobs or <DATA_DIR>/exports for export jobs.
func TrustedJobDir(cfg *config.Config, kind string) string {
	dataDir := "."
	if cfg != nil && cfg.DataDir != "" {
		dataDir = cfg.DataDir
	}
	if kind == KindImport {
		return filepath.Join(dataDir, "imports")
	}
	return filepath.Join(dataDir, "exports")
}

// ResolveTrustedJobPath resolves rawPath (handling symlinks) and ensures it resides inside TrustedJobDir.
func ResolveTrustedJobPath(cfg *config.Config, rawPath, kind string) (string, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", false
	}
	baseDir := TrustedJobDir(cfg, kind)
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", false
	}
	if realBase, err := filepath.EvalSymlinks(absBase); err == nil {
		absBase = realBase
	}
	absTarget, err := filepath.Abs(trimmed)
	if err != nil {
		return "", false
	}
	if realTarget, err := filepath.EvalSymlinks(absTarget); err == nil {
		absTarget = realTarget
	} else {
		parent := filepath.Dir(absTarget)
		if realParent, pErr := filepath.EvalSymlinks(parent); pErr == nil {
			absTarget = filepath.Join(realParent, filepath.Base(absTarget))
		}
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return absTarget, true
}

// UnlinkTrustedJobPath deletes rawPath only when inside TrustedJobDir; untrusted paths are preserved and logged.
func UnlinkTrustedJobPath(cfg *config.Config, rawPath, kind, jobID string, logger *slog.Logger) bool {
	p, ok := ResolveTrustedJobPath(cfg, rawPath, kind)
	if !ok {
		if logger != nil {
			logger.Warn(
				"Skipped cleanup for gallery job with untrusted path",
				slog.String("kind", kind),
				slog.String("job_id", jobID),
				slog.String("path", rawPath),
			)
		}
		return false
	}
	_ = os.Remove(p)
	return true
}

// TerminalUpdate builds a clean terminal job update map clearing lease fields and setting completed_at.
func (s *Service) TerminalUpdate(status string, stage string, message string, errMsg *string, extra map[string]any) map[string]any {
	nowStr := utils.UTCNow(s.now())
	var errVal any
	if errMsg != nil {
		errVal = *errMsg
	}
	u := map[string]any{
		"status":           status,
		"stage":            stage,
		"message":          message,
		"progress":         100,
		"completed_at":     nowStr,
		"updated_at":       nowStr,
		"lease_owner":      nil,
		"lease_expires_at": nil,
		"error":            errVal,
	}
	maps.Copy(u, extra)
	return u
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

// PublishJobSSE pushes updated job status to active SSE subscribers for job.Kind/job.JobID.
func (s *Service) PublishJobSSE(job *coordination.GalleryJob) {
	if job == nil {
		return
	}
	feed, ok := s.feeds[job.Kind]
	desc, descOK := JobKinds[job.Kind]
	if !ok || !descOK {
		return
	}
	feed.Publish(job.JobID, ssefeed.Event{
		Event: desc.EventName,
		Data:  BuildPayloadForKind(job.Kind, job),
	})
}

// UpdateAndPublish updates a leased gallery job and publishes the latest payload to SSE subscribers.
func (s *Service) UpdateAndPublish(
	ctx context.Context,
	jobID string,
	updates map[string]any,
	leaseOwner string,
	metricName string,
) *coordination.GalleryJob {
	return s.updateAndPublish(ctx, jobID, updates, leaseOwner, metricName)
}

func (s *Service) updateAndPublish(
	ctx context.Context,
	jobID string,
	updates map[string]any,
	leaseOwner string,
	metricName string,
) *coordination.GalleryJob {
	job, err := s.coord.UpdateGalleryJob(ctx, jobID, updates, leaseOwner, s.now(), metricName)
	if err != nil {
		if s.logger != nil {
			s.logger.Debug("UpdateGalleryJob failed", slog.String("job_id", jobID), slog.String("error", err.Error()))
		}
		return nil
	}
	if job != nil {
		s.PublishJobSSE(job)
	}
	return job
}

type progressThrottler struct {
	mu          sync.Mutex
	minInterval time.Duration
	minItems    int
	lastEmitAt  time.Time
	lastItems   int64
	lastStage   string
	emitFn      func(updates map[string]any)
}

func newProgressThrottler(emitFn func(map[string]any)) *progressThrottler {
	return &progressThrottler{
		minInterval: ProgressMinInterval,
		minItems:    ProgressMinItems,
		emitFn:      emitFn,
	}
}

func progressItemCount(updates map[string]any) int64 {
	for _, key := range []string{"processed_count", "compared_count", "exported_count", "uploaded_count"} {
		v, ok := updates[key]
		if !ok {
			continue
		}
		switch n := v.(type) {
		case int:
			return int64(n)
		case int64:
			return n
		case float64:
			return int64(n)
		default:
			return 0
		}
	}
	return 0
}

func (t *progressThrottler) Emit(updates map[string]any, force bool) {
	stage, _ := updates["stage"].(string)
	itemCount := progressItemCount(updates)
	now := time.Now()

	t.mu.Lock()
	if !force {
		if stage == t.lastStage &&
			itemCount-t.lastItems < int64(t.minItems) &&
			now.Sub(t.lastEmitAt) < t.minInterval {
			t.mu.Unlock()
			return
		}
	}
	t.lastEmitAt = now
	t.lastStage = stage
	t.lastItems = itemCount
	t.mu.Unlock()

	t.emitFn(updates)
}

// GetJob fetches a stored job by kind and ID, returning 404 DomainError if missing.
func (s *Service) GetJob(ctx context.Context, kind, jobID string) (*coordination.GalleryJob, error) {
	job, err := s.coord.GetGalleryJob(ctx, kind, jobID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		desc, ok := JobKinds[kind]
		detail := "Gallery job not found"
		if ok {
			detail = desc.NotFoundDetail
		}
		return nil, domainNotFound(detail)
	}
	return job, nil
}

// CancelNodeImageUploadJob requests cooperative cancellation of a queued or running nodeimage_upload job.
func (s *Service) CancelNodeImageUploadJob(ctx context.Context, jobID string) (any, error) {
	job, err := s.coord.RequestGalleryJobCancellation(ctx, KindNodeImageUpload, jobID, s.now())
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, domainNotFound(JobKinds[KindNodeImageUpload].NotFoundDetail)
	}
	s.PublishJobSSE(job)
	return BuildNodeImagePayload(job), nil
}

// CleanupDownloadedExportJob deletes the SQLite export row and its trusted archive file.
func (s *Service) CleanupDownloadedExportJob(ctx context.Context, jobID string) {
	job, err := s.coord.DeleteGalleryJob(ctx, KindExport, jobID)
	if err != nil || job == nil || job.Path == nil {
		return
	}
	UnlinkTrustedJobPath(s.cfgStore.Load(), *job.Path, KindExport, jobID, s.logger)
}

// StreamJobSSE streams Server-Sent Events for kind/jobID until terminal state or client disconnect.
func (s *Service) StreamJobSSE(ctx context.Context, kind, jobID, clientIP string, w http.ResponseWriter) error {
	desc, ok := JobKinds[kind]
	if !ok {
		return domainNotFound("Gallery job not found")
	}
	feed := s.feeds[kind]

	conn, err := ssefeed.OpenConnection(ctx, s.sseLimit, clientIP)
	if err != nil {
		return err
	}
	defer func() {
		// Cleanup under Background so client disconnect does not abort SQLite release.
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn.Close(cleanCtx)
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	fw := ssefeed.NewFrameWriter(w)
	writeBytes := func(b []byte) error {
		if err := fw.WriteFrame(b); err != nil {
			return err
		}
		conn.MarkSent()
		return nil
	}

	subCh, unsub := feed.Subscribe(ctx, jobID)
	defer unsub()

	initialJob, err := s.coord.GetGalleryJob(ctx, kind, jobID)
	if err != nil {
		return err
	}
	if initialJob == nil {
		frame, ferr := ssefeed.SerializeSSEEvent("error", map[string]any{"detail": desc.NotFoundDetail}, nil)
		if ferr != nil {
			return ferr
		}
		return writeBytes(frame)
	}

	initialFrame, err := ssefeed.SerializeSSEEvent(desc.EventName, BuildPayloadForKind(kind, initialJob), nil)
	if err != nil {
		return err
	}
	if err := writeBytes(initialFrame); err != nil {
		return nil
	}
	if desc.IsTerminal(initialJob.Status) {
		return nil
	}

	for {
		waitDur := conn.WaitTimeout(SSEIdleCheckInterval)
		timer := time.NewTimer(waitDur)
		var ev ssefeed.Event
		gotEvent := false
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case ev = <-subCh:
			timer.Stop()
			gotEvent = true
		case <-timer.C:
		}

		if gotEvent {
			// Activity path: renew the slot by absolute deadline even when
			// frames keep flowing and the idle heartbeat never fires.
			if !conn.EnsureLease(ctx) {
				return nil
			}
			if ev.Missing {
				return nil
			}
			frame, err := ssefeed.SerializeEventFrame(ev)
			if err != nil {
				return err
			}
			if err := writeBytes(frame); err != nil {
				return nil
			}
			// Check terminal state via status string on typed struct or map.
			if isTerminalPayload(desc, ev.Data) {
				return nil
			}
			continue
		}

		switch conn.Heartbeat(ctx) {
		case "stop":
			return nil
		case "keepalive":
			if err := writeBytes([]byte(ssefeed.KeepAliveFrame)); err != nil {
				return nil
			}
		}
	}
}

func isTerminalPayload(desc JobKindDescriptor, data any) bool {
	switch p := data.(type) {
	case galleryschema.GalleryExportJobStatus:
		return desc.IsTerminal(p.Status)
	case galleryschema.GallerySyncJobStatus:
		return desc.IsTerminal(p.Status)
	case galleryschema.GalleryImportJobStatus:
		return desc.IsTerminal(p.Status)
	case nodeimageschema.NodeImageUploadJobStatus:
		return desc.IsTerminal(p.Status)
	case assistantschema.AssistantGalleryBatchJobStatus:
		return desc.IsTerminal(p.Status)
	case map[string]any:
		st, _ := p["status"].(string)
		return desc.IsTerminal(st)
	default:
		return false
	}
}

// RunDispatcher runs the leased claim loop for kind until ctx is cancelled.
func (s *Service) RunDispatcher(ctx context.Context, kind, workerID string) error {
	desc, ok := JobKinds[kind]
	if !ok {
		return fmt.Errorf("unknown gallery job kind %q", kind)
	}
	var runner func(context.Context, *coordination.GalleryJob, string) error
	switch kind {
	case KindExport:
		runner = s.RunExportJob
	case KindSync:
		runner = s.RunSyncJob
	case KindImport:
		runner = s.RunImportJob
	case KindNodeImageUpload:
		runner = s.RunNodeImageUploadJob
	case KindAIAnalyze:
		if s.aiAnalyzeRunner == nil {
			return fmt.Errorf("no AI analyze runner registered for gallery job kind %q", kind)
		}
		runner = s.aiAnalyzeRunner
	default:
		return fmt.Errorf("no dispatcher runner for gallery job kind %q", kind)
	}

	s.logger.Info("Gallery dispatcher started", slog.String("kind", kind), slog.String("worker_id", workerID))

	return claimloop.Run[coordination.GalleryJob](ctx, claimloop.Config[coordination.GalleryJob]{
		Name:         "gallery_" + kind,
		IdleInterval: DispatchInterval,
		MaxBackoff:   DispatchMaxIdleBackoff,
		KickCh:       s.kicks[kind],
		Logger:       s.logger,
		RunningLimit: func() int {
			return max(1, desc.RunningLimit)
		},
		PrecheckFn: func(c context.Context) (bool, error) {
			return s.coord.HasClaimableGalleryJob(c, kind, s.now())
		},
		ClaimFn: func(c context.Context) (*coordination.GalleryJob, error) {
			owner := fmt.Sprintf("gallery-%s:%s:%s", kind, workerID, utils.NewCorrelationID())
			now := s.now()
			exp := now.Add(time.Duration(GalleryJobLeaseSeconds) * time.Second)
			job, err := s.coord.ClaimNextGalleryJob(c, kind, owner, exp, now, desc.RunningLimit, desc.CountedKinds)
			if err != nil || job == nil {
				return nil, err
			}
			job.LeaseOwner = &owner
			return job, nil
		},
		RunFn: func(runCtx context.Context, job *coordination.GalleryJob) error {
			leaseOwner := ""
			if job.LeaseOwner != nil {
				leaseOwner = *job.LeaseOwner
			}
			return s.runClaimedJobWithLeaseRenewal(runCtx, kind, job, leaseOwner, runner)
		},
	})
}

func (s *Service) runClaimedJobWithLeaseRenewal(
	ctx context.Context,
	kind string,
	job *coordination.GalleryJob,
	leaseOwner string,
	runner func(context.Context, *coordination.GalleryJob, string) error,
) error {
	jobCtx, cancelJob := context.WithCancel(ctx)
	defer cancelJob()

	eg, gCtx := errgroup.WithContext(jobCtx)
	eg.Go(func() error {
		defer cancelJob()
		return runner(gCtx, job, leaseOwner)
	})

	if leaseOwner != "" {
		renewEvery := GalleryJobLeaseSeconds / 3
		if kind == KindAIAnalyze {
			renewEvery = 60
		}
		interval := time.Duration(max(5, renewEvery)) * time.Second
		leaseDur := time.Duration(GalleryJobLeaseSeconds) * time.Second
		// Local view of the lease expiry, anchored to the pre-write moment
		// of every successful renewal. Without a deadline, persistent
		// renewal errors (e.g. a wedged SQLite) would retry forever while
		// the DB lease expires and a second instance claims the same job;
		// RenewUntilLost now gives up once the remaining budget no longer
		// fits another retry, matching the imagejobs lease guard.
		leaseDeadline := s.now().Add(leaseDur)
		eg.Go(func() error {
			return leaserenewal.RenewUntilLost(gCtx, leaserenewal.Config{
				Interval:           interval,
				RetryInterval:      5 * time.Second,
				MinimumRetryBudget: 5 * time.Second,
				Deadline: func() time.Time {
					return leaseDeadline
				},
				RenewFn: func(rCtx context.Context) (bool, error) {
					started := s.now()
					renewed, err := s.coord.RenewGalleryJobLease(rCtx, job.JobID, leaseOwner, started.Add(leaseDur), started)
					if err == nil && renewed && started.Add(leaseDur).After(leaseDeadline) {
						leaseDeadline = started.Add(leaseDur)
					}
					return renewed, err
				},
				OnLost: func() {
					if s.logger != nil {
						s.logger.Warn("Gallery job lease lost; cancelling runner",
							slog.String("kind", kind),
							slog.String("job_id", job.JobID),
						)
					}
					cancelJob()
				},
			})
		})
	}

	return eg.Wait()
}

// SelectionFilterReqToFilters converts a GallerySelectionFilterRequest into normalized gallerystore.Filters.
func SelectionFilterReqToFilters(req galleryschema.GallerySelectionFilterRequest) (*gallerystore.Filters, error) {
	dateFrom, err := gallerystore.NormalizeGalleryDateFilter(req.DateFrom, false)
	if err != nil {
		return nil, domainUnprocessable(err.Error())
	}
	dateTo, err := gallerystore.NormalizeGalleryDateFilter(req.DateTo, true)
	if err != nil {
		return nil, domainUnprocessable(err.Error())
	}
	var fav, mask *int
	if req.Favorite != nil {
		v := 0
		if *req.Favorite {
			v = 1
		}
		fav = &v
	}
	if req.MaskOnly != nil {
		v := 0
		if *req.MaskOnly {
			v = 1
		}
		mask = &v
	}
	strVal := func(p *string) string {
		if p == nil {
			return ""
		}
		return strings.TrimSpace(*p)
	}
	return &gallerystore.Filters{
		Prompt:       strVal(req.Prompt),
		Model:        strVal(req.Model),
		Preset:       strVal(req.Preset),
		Size:         strVal(req.Size),
		DateFrom:     dateFrom,
		DateTo:       dateTo,
		Favorite:     fav,
		MaskOnly:     mask,
		CollectionID: strVal(req.CollectionID),
	}, nil
}

// FiltersToMap converts gallerystore.Filters to the canonical Python selection-token filter dictionary.
func FiltersToMap(f *gallerystore.Filters) map[string]any {
	if f == nil {
		f = &gallerystore.Filters{}
	}
	var favVal, maskVal any
	if f.Favorite != nil {
		favVal = *f.Favorite != 0
	}
	if f.MaskOnly != nil {
		maskVal = *f.MaskOnly != 0
	}
	return map[string]any{
		"prompt":        f.Prompt,
		"model":         f.Model,
		"preset":        f.Preset,
		"size":          f.Size,
		"date_from":     nullableFilterStr(f.DateFrom),
		"date_to":       nullableFilterStr(f.DateTo),
		"favorite":      favVal,
		"mask_only":     maskVal,
		"collection_id": f.CollectionID,
	}
}

func nullableFilterStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// FiltersFromMap parses a stored filter dictionary (Python or Go format) back into gallerystore.Filters.
func FiltersFromMap(m map[string]any) (*gallerystore.Filters, error) {
	if m == nil {
		return &gallerystore.Filters{}, nil
	}
	strField := func(k string) string {
		if v, ok := m[k].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	optStrPtr := func(k string) *string {
		v, ok := m[k]
		if !ok || v == nil {
			return nil
		}
		if s, ok := v.(string); ok {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				return nil
			}
			return &trimmed
		}
		return nil
	}
	dateFrom, err := gallerystore.NormalizeGalleryDateFilter(optStrPtr("date_from"), false)
	if err != nil {
		return nil, domainUnprocessable(err.Error())
	}
	dateTo, err := gallerystore.NormalizeGalleryDateFilter(optStrPtr("date_to"), true)
	if err != nil {
		return nil, domainUnprocessable(err.Error())
	}
	return &gallerystore.Filters{
		Prompt:       strField("prompt"),
		Model:        strField("model"),
		Preset:       strField("preset"),
		Size:         strField("size"),
		DateFrom:     dateFrom,
		DateTo:       dateTo,
		Favorite:     gallerystore.NormalizeGalleryFilterBool(m["favorite"]),
		MaskOnly:     gallerystore.NormalizeGalleryFilterBool(m["mask_only"]),
		CollectionID: strField("collection_id"),
	}, nil
}

// CreateSelectionToken stores a 15-minute filter snapshot in SQLite gallery_jobs(kind="batch_selection").
func (s *Service) CreateSelectionToken(ctx context.Context, req galleryschema.GallerySelectionTokenRequest) (galleryschema.GallerySelectionTokenResponse, error) {
	filters, err := SelectionFilterReqToFilters(req.Filters)
	if err != nil {
		return galleryschema.GallerySelectionTokenResponse{}, err
	}
	count, err := s.gallery.GetGalleryCount(ctx, filters)
	if err != nil {
		return galleryschema.GallerySelectionTokenResponse{}, err
	}
	if count <= 0 {
		return galleryschema.GallerySelectionTokenResponse{}, domainNotFound("No images match selection")
	}

	now := s.now()
	_, _ = s.coord.CleanupStaleGalleryJobs(ctx, KindSelectionToken, SelectionTokenTTLSeconds, []string{"success", "error"}, now)
	token := "sel-" + randomHex(16)
	expiresAt := utils.UTCNow(now.Add(time.Duration(SelectionTokenTTLSeconds) * time.Second))
	nowStr := utils.UTCNow(now)
	msg := "Gallery batch selection token"
	stage := "ready"
	_, err = s.coord.CreateGalleryJob(ctx, &coordination.GalleryJob{
		JobID:          token,
		Kind:           KindSelectionToken,
		Status:         "success",
		Stage:          &stage,
		Message:        &msg,
		Progress:       100,
		RequestedCount: int64(count),
		CreatedAt:      nowStr,
		CompletedAt:    &nowStr,
		UpdatedAt:      nowStr,
		Payload: map[string]any{
			"filters":    FiltersToMap(filters),
			"expires_at": expiresAt,
		},
	}, now)
	if err != nil {
		return galleryschema.GallerySelectionTokenResponse{}, err
	}
	return galleryschema.GallerySelectionTokenResponse{
		SelectionToken: token,
		Count:          count,
		ExpiresAt:      expiresAt,
	}, nil
}

func parseTokenTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if strings.HasSuffix(s, "Z") {
		s = strings.TrimSuffix(s, "Z") + "+00:00"
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ResolveSelectionToken validates and decodes a stored batch_selection token into gallery Filters and raw map.
func (s *Service) ResolveSelectionToken(ctx context.Context, selectionToken string) (*gallerystore.Filters, map[string]any, error) {
	token := strings.TrimSpace(selectionToken)
	if token == "" {
		return nil, nil, domainUnprocessable("selection_token is required")
	}
	job, err := s.coord.GetGalleryJob(ctx, KindSelectionToken, token)
	if err != nil {
		return nil, nil, err
	}
	if job == nil {
		return nil, nil, domainNotFound("Gallery selection token not found")
	}
	expStr, _ := job.Payload["expires_at"].(string)
	expAt, ok := parseTokenTimestamp(expStr)
	if !ok || !expAt.After(s.now()) {
		_, _ = s.coord.DeleteGalleryJob(ctx, KindSelectionToken, token)
		return nil, nil, domainNotFound("Gallery selection token expired")
	}
	filterMap, ok := job.Payload["filters"].(map[string]any)
	if !ok {
		_, _ = s.coord.DeleteGalleryJob(ctx, KindSelectionToken, token)
		return nil, nil, domainNotFound("Gallery selection token not found")
	}
	filters, err := FiltersFromMap(filterMap)
	if err != nil {
		return nil, nil, err
	}
	return filters, filterMap, nil
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
