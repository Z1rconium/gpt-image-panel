package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/agentclient"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

const (
	DefaultDetailLimit = 200
	MaxDetailLimit     = 400
	EventPurgeInterval = 60 * time.Second
	DeleteWaitTimeout  = 10 * time.Second
)

// Service implements Agent conversation CRUD, turn admission, cancellation, reconciliation, and streaming.
type Service struct {
	cfgStore       *config.Store
	store          *agentstore.Store
	gallery        *gallerystore.Store
	imageJobs      *imagejobs.Service
	assistant      *assistantsvc.Service
	visionPreviews *visionpreviews.Service
	pool           *httpx.ClientPool
	client         *agentclient.Client
	sseLimit       *ssefeed.Limiter
	topology       *ssefeed.InstanceTopology
	logger         *slog.Logger
	workerID       string
	nowFn          func() time.Time
	metricsStore   *observability.MetricsStore

	runCtx       context.Context
	runCancel    context.CancelFunc
	admissionsWG sync.WaitGroup
	finalizersWG sync.WaitGroup

	mu           sync.Mutex
	activeTurns  map[string]bool
	reservations int
	cancelChans  map[string]chan struct{}
	wakeupSubs   map[string]map[chan struct{}]struct{}
	turnPollers  map[string]*turnEventPoller

	lastPurgeUnixNano atomic.Int64
}

// Option customizes Agent Service construction.
type Option func(*Service)

// WithHTTPPool injects a shared outbound HTTP client pool.
func WithHTTPPool(pool *httpx.ClientPool) Option {
	return func(s *Service) { s.pool = pool }
}

// WithLogger overrides the service logger.
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) { s.logger = l }
}

// WithWorkerID overrides the lease-owner worker prefix.
func WithWorkerID(id string) Option {
	return func(s *Service) { s.workerID = id }
}

// WithSSELimiter overrides the SSE slot limiter (for sharing across services).
func WithSSELimiter(lim *ssefeed.Limiter) Option {
	return func(s *Service) {
		if lim != nil {
			s.sseLimit = lim
		}
	}
}

// WithTopology attaches an InstanceTopology tracker for single-instance SSE wakeup mode.
func WithTopology(t *ssefeed.InstanceTopology) Option {
	return func(s *Service) { s.topology = t }
}

// NewService constructs an Agent Service.
func NewService(
	cfgStore *config.Store,
	coord *coordination.Store,
	store *agentstore.Store,
	gallery *gallerystore.Store,
	imageJobs *imagejobs.Service,
	assistant *assistantsvc.Service,
	visionPreviews *visionpreviews.Service,
	metrics *observability.MetricsStore,
	opts ...Option,
) *Service {
	var cfg *config.Config
	if cfgStore != nil {
		cfg = cfgStore.Load()
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	s := &Service{
		cfgStore:       cfgStore,
		store:          store,
		gallery:        gallery,
		imageJobs:      imageJobs,
		assistant:      assistant,
		visionPreviews: visionPreviews,
		sseLimit:       ssefeed.NewLimiter(cfgStore, coord, metrics),
		logger:         slog.Default(),
		workerID:       "go-" + utils.NewCorrelationID()[:8],
		nowFn:          func() time.Time { return time.Now().UTC() },
		metricsStore:   metrics,
		runCtx:         runCtx,
		runCancel:      runCancel,
		activeTurns:    make(map[string]bool),
		cancelChans:    make(map[string]chan struct{}),
		wakeupSubs:     make(map[string]map[chan struct{}]struct{}),
		turnPollers:    make(map[string]*turnEventPoller),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.pool == nil {
		s.pool = httpx.NewClientPool(cfg, httpx.WithConfigStore(cfgStore))
	}
	if s.client == nil {
		s.client = agentclient.NewClient(cfgStore, s.pool)
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	return s
}

func (s *Service) config() *config.Config {
	if s.cfgStore != nil {
		return s.cfgStore.Load()
	}
	return nil
}

func (s *Service) now() time.Time {
	return s.nowFn().UTC()
}

func (s *Service) ensureCancelChan(turnID string) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := s.cancelChans[turnID]
	if ch == nil {
		ch = make(chan struct{})
		s.cancelChans[turnID] = ch
	}
	return ch
}

func (s *Service) wakeTurnCancel(turnID string) {
	s.mu.Lock()
	ch := s.cancelChans[turnID]
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	s.mu.Unlock()
}

func (s *Service) subscribeWakeup(turnID string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	set := s.wakeupSubs[turnID]
	if set == nil {
		set = make(map[chan struct{}]struct{})
		s.wakeupSubs[turnID] = set
	}
	set[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		if cur := s.wakeupSubs[turnID]; cur != nil {
			delete(cur, ch)
			if len(cur) == 0 {
				delete(s.wakeupSubs, turnID)
			}
		}
		s.mu.Unlock()
	}
}

func (s *Service) notifyTurnWakeup(turnID string) {
	s.mu.Lock()
	set := s.wakeupSubs[turnID]
	for ch := range set {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()
}

// turnEventPoller coalesces cross-worker event polling for one turn: a
// single goroutine watches the shared event cursor and wakes every local
// subscriber, so N subscribers on the same turn cost one DB poll per tick
// instead of N.
type turnEventPoller struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	refs   int
}

// subscribeTurnPoller joins (or starts) the coalesced poller for turnID and
// returns a release func. The poller stops once the last subscriber releases.
func (s *Service) subscribeTurnPoller(turnID string) func() {
	parent := context.Background()
	s.mu.Lock()
	if s.runCtx != nil {
		parent = s.runCtx
	}
	p := s.turnPollers[turnID]
	if p == nil {
		ctx, cancel := context.WithCancel(parent)
		p = &turnEventPoller{cancel: cancel}
		s.turnPollers[turnID] = p
		p.wg.Add(1)
		go p.poll(ctx, s, turnID)
	}
	p.refs++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if cur := s.turnPollers[turnID]; cur == p {
			p.refs--
			if p.refs <= 0 {
				delete(s.turnPollers, turnID)
				p.cancel()
				s.mu.Unlock()
				p.wg.Wait()
				return
			}
		}
		s.mu.Unlock()
	}
}

func (p *turnEventPoller) poll(ctx context.Context, s *Service, turnID string) {
	defer p.wg.Done()
	last, err := s.store.ReadEventCursor(ctx, turnID)
	if err != nil {
		last = 0
	}
	tick := time.NewTimer(DefaultEventPollTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		cur, err := s.store.ReadEventCursor(ctx, turnID)
		if err == nil && cur > last {
			last = cur
			s.notifyTurnWakeup(turnID)
		}
		tick.Reset(DefaultEventPollTick)
	}
}

func (s *Service) cleanupTurnHandles(turnID string) {
	s.mu.Lock()
	delete(s.cancelChans, turnID)
	delete(s.activeTurns, turnID)
	s.mu.Unlock()
	s.notifyTurnWakeup(turnID)
}

// WaitAdmissions waits for in-flight turn admissions after HTTP shutdown.
func (s *Service) WaitAdmissions(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.admissionsWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown signals active turns to interrupt cleanly and waits for finalizers to persist.
func (s *Service) Shutdown(ctx context.Context) error {
	s.runCancel()
	done := make(chan struct{})
	go func() {
		s.finalizersWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ListConversations returns Agent conversations sorted by most recently updated.
func (s *Service) ListConversations(ctx context.Context) (agentschema.AgentConversationListResponse, error) {
	items, err := s.store.ListConversations(ctx, 0)
	if err != nil {
		return agentschema.AgentConversationListResponse{}, err
	}
	return agentschema.AgentConversationListResponse{Items: items}, nil
}

// CreateConversation creates a new conversation or returns 409 if the cap is reached.
func (s *Service) CreateConversation(ctx context.Context, req agentschema.AgentConversationCreateRequest) (agentschema.AgentConversationSummary, error) {
	c, err := s.store.CreateConversation(ctx, req.Title)
	if err != nil {
		if errors.Is(err, agentstore.ErrConversationLimit) {
			return agentschema.AgentConversationSummary{}, &coreerrors.DomainError{Status: http.StatusConflict, Detail: err.Error(), Err: err}
		}
		return agentschema.AgentConversationSummary{}, err
	}
	return *c, nil
}

// RenameConversation sets a user-defined title or returns 404.
func (s *Service) RenameConversation(ctx context.Context, conversationID string, req agentschema.AgentConversationRenameRequest) (agentschema.AgentConversationSummary, error) {
	c, err := s.store.RenameConversation(ctx, conversationID, req.Title)
	if err != nil {
		return agentschema.AgentConversationSummary{}, err
	}
	if c == nil {
		return agentschema.AgentConversationSummary{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent conversation not found"}
	}
	return *c, nil
}

// DeleteConversation cancels any active turn, waits briefly for cleanup, and deletes the conversation.
func (s *Service) DeleteConversation(ctx context.Context, conversationID string) error {
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return err
	}
	if conv == nil {
		return &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent conversation not found"}
	}
	if conv.ActiveTurnID != nil && *conv.ActiveTurnID != "" {
		tid := *conv.ActiveTurnID
		_, _ = s.store.RequestTurnCancel(ctx, tid)
		s.wakeTurnCancel(tid)
		deadline := time.Now().Add(DeleteWaitTimeout)
		for time.Now().Before(deadline) {
			tr, cerr := s.store.GetTurn(ctx, tid)
			if cerr != nil || tr == nil || agentstore.TerminalTurnStatuses[tr.Status] {
				break
			}
			timer := time.NewTimer(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	_, err = s.store.DeleteConversation(ctx, conversationID)
	return err
}

func (s *Service) purgeEventsIfDue(ctx context.Context) {
	nowNano := time.Now().UnixNano()
	last := s.lastPurgeUnixNano.Load()
	if nowNano-last < int64(EventPurgeInterval) {
		return
	}
	if !s.lastPurgeUnixNano.CompareAndSwap(last, nowNano) {
		return
	}
	retSec := 3600
	if cfg := s.config(); cfg != nil && cfg.AgentEventRetentionSeconds > 0 {
		retSec = cfg.AgentEventRetentionSeconds
	}
	_, _ = s.store.PurgeTurnEvents(ctx, retSec)
}

// StartTurn validates, enforces idempotency + active capacity, freezes snapshots, persists, and spawns runner.
func (s *Service) StartTurn(ctx context.Context, conversationID string, req agentschema.AgentTurnRequest) (agentschema.AgentTurnAccepted, error) {
	// Idempotent client_turn_id replay check FIRST — succeeds with 200 even under active turn limits.
	if existing, err := s.store.GetTurnByClientID(ctx, conversationID, req.ClientTurnID); err == nil && existing != nil {
		return turnAccepted(existing, false), nil
	}

	maxActive := 4
	if cfg := s.config(); cfg != nil && cfg.AgentMaxActiveTurns > 0 {
		maxActive = cfg.AgentMaxActiveTurns
	}

	s.mu.Lock()
	if len(s.activeTurns)+s.reservations >= maxActive {
		s.mu.Unlock()
		if existing, err := s.store.GetTurnByClientID(ctx, conversationID, req.ClientTurnID); err == nil && existing != nil {
			return turnAccepted(existing, false), nil
		}
		return agentschema.AgentTurnAccepted{}, &coreerrors.DomainError{
			Status: http.StatusTooManyRequests,
			Detail: "Too many Agent turns are running. Try again shortly.",
		}
	}
	s.reservations++
	s.mu.Unlock()

	type admitOutcome struct {
		res agentschema.AgentTurnAccepted
		err error
	}
	outCh := make(chan admitOutcome, 1)
	s.admissionsWG.Add(1)
	go func() {
		defer s.admissionsWG.Done()
		defer func() {
			s.mu.Lock()
			if s.reservations > 0 {
				s.reservations--
			}
			s.mu.Unlock()
		}()
		// Shield admission from HTTP caller disconnect so no accepted row is orphaned.
		admitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := s.createReservedTurn(admitCtx, conversationID, req)
		outCh <- admitOutcome{res: res, err: err}
	}()

	select {
	case out := <-outCh:
		return out.res, out.err
	case <-ctx.Done():
		return agentschema.AgentTurnAccepted{}, ctx.Err()
	}
}

func (s *Service) createReservedTurn(ctx context.Context, conversationID string, req agentschema.AgentTurnRequest) (agentschema.AgentTurnAccepted, error) {
	if replay, err := s.store.GetTurnByClientID(ctx, conversationID, req.ClientTurnID); err == nil && replay != nil {
		return turnAccepted(replay, false), nil
	}
	agentRT, err := s.assistant.ResolveAgentRuntime(ctx, nil)
	if err != nil {
		return agentschema.AgentTurnAccepted{}, err
	}
	if agentRT.WebSearchEnabled && (!agentRT.WebSearchSupported || agentRT.Assistant.APIPath != apipaths.ResponsesAPIPath) {
		return agentschema.AgentTurnAccepted{}, &coreerrors.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "Web search requires a Responses endpoint and declared model support. Disable web search or update Agent settings.",
		}
	}

	_, _ = s.store.SweepStaleTurns(ctx)
	s.purgeEventsIfDue(ctx)

	presetID, presetSnap, err := s.imageJobs.BuildActivePresetSnapshot(ctx)
	if err != nil {
		return agentschema.AgentTurnAccepted{}, err
	}
	allowImages := !agentRT.WebSearchEnabled
	if req.AllowImageTools != nil {
		allowImages = *req.AllowImageTools
	}
	snapshot := assistantsvc.BuildAgentExecutionSnapshot(agentRT)
	snapshot["image"] = map[string]any{
		"preset_id": presetID,
		"preset":    presetSnap,
	}
	snapshot["capabilities"] = map[string]any{
		"image_tools": allowImages,
	}

	var attIDs, colIDs []string
	for _, a := range req.Attachments {
		if a.Kind == "asset" {
			colIDs = append(colIDs, a.CollectionID)
		} else {
			attIDs = append(attIDs, a.ImageID)
		}
	}

	leaseSec := 60
	if cfg := s.config(); cfg != nil && cfg.AgentTurnLeaseSeconds > 0 {
		leaseSec = cfg.AgentTurnLeaseSeconds
	}
	leaseExpStr := utils.UTCNow(s.now().Add(time.Duration(leaseSec) * time.Second))

	turn, created, err := s.store.CreateTurn(ctx, conversationID, agentstore.CreateTurnParams{
		ClientTurnID:       req.ClientTurnID,
		Text:               req.Text,
		AttachmentImageIDs: attIDs,
		AssetCollectionIDs: colIDs,
		Model:              agentRT.Assistant.Model,
		ImageParams: map[string]any{
			"size":          req.ImageParams.Size,
			"quality":       req.ImageParams.Quality,
			"output_format": req.ImageParams.OutputFormat,
		},
		LeaseExpiresAt:    leaseExpStr,
		Action:            req.Action,
		SourceTurnID:      req.SourceTurnID,
		BranchRevision:    req.BranchRevision,
		WebSearchEnabled:  agentRT.WebSearchEnabled,
		ExecutionSnapshot: snapshot,
	})
	if err != nil {
		switch {
		case errors.Is(err, agentstore.ErrTurnConflict), errors.Is(err, agentstore.ErrConversationLimit):
			return agentschema.AgentTurnAccepted{}, &coreerrors.DomainError{Status: http.StatusConflict, Detail: stripSentinelPrefix(err.Error()), Err: err}
		case errors.Is(err, agentstore.ErrAttachment):
			return agentschema.AgentTurnAccepted{}, &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: stripSentinelPrefix(err.Error()), Err: err}
		default:
			return agentschema.AgentTurnAccepted{}, err
		}
	}
	if turn == nil {
		return agentschema.AgentTurnAccepted{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent conversation not found"}
	}
	if created {
		s.spawnTurn(turn.ID)
	}
	return turnAccepted(turn, created), nil
}

func stripSentinelPrefix(msg string) string {
	for _, prefix := range []string{
		agentstore.ErrTurnConflict.Error() + ": ",
		agentstore.ErrConversationLimit.Error() + ": ",
		agentstore.ErrAttachment.Error() + ": ",
	} {
		if len(msg) > len(prefix) && msg[:len(prefix)] == prefix {
			return msg[len(prefix):]
		}
	}
	return msg
}

func (s *Service) spawnTurn(turnID string) {
	s.mu.Lock()
	s.activeTurns[turnID] = true
	s.mu.Unlock()
	// Add must happen in the spawning goroutine before Wait can observe a
	// zero counter, otherwise Shutdown could pass finalizersWG.Wait() and
	// close the DB while this turn is still finalizing.
	s.finalizersWG.Add(1)
	go func() {
		defer s.finalizersWG.Done()
		s.executeTurn(s.runCtx, turnID)
	}()
}

func turnAccepted(turn *agentstore.TurnRecord, created bool) agentschema.AgentTurnAccepted {
	return agentschema.AgentTurnAccepted{
		TurnID:             turn.ID,
		ConversationID:     turn.ConversationID,
		RoundNo:            turn.RoundNo,
		Status:             turn.Status,
		UserMessageID:      turn.UserMessageID,
		AssistantMessageID: turn.AssistantMessageID,
		Replayed:           !created,
	}
}

func turnStatusDTO(turn *agentstore.TurnRecord) agentschema.AgentTurnStatus {
	return agentschema.AgentTurnStatus{
		TurnID:         turn.ID,
		ConversationID: turn.ConversationID,
		RoundNo:        turn.RoundNo,
		Status:         turn.Status,
		RoundsUsed:     turn.RoundsUsed,
		ErrorMessage:   turn.ErrorMessage,
	}
}

// GetTurnStatus fetches current status for turnID or 404.
func (s *Service) GetTurnStatus(ctx context.Context, turnID string) (agentschema.AgentTurnStatus, error) {
	tr, err := s.store.GetTurn(ctx, turnID)
	if err != nil {
		return agentschema.AgentTurnStatus{}, err
	}
	if tr == nil {
		return agentschema.AgentTurnStatus{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent turn not found"}
	}
	return turnStatusDTO(tr), nil
}

// CancelTurn flags cancel_requested=1 and wakes any local runner cleanly.
func (s *Service) CancelTurn(ctx context.Context, turnID string) (agentschema.AgentTurnStatus, error) {
	tr, err := s.store.RequestTurnCancel(ctx, turnID)
	if err != nil {
		return agentschema.AgentTurnStatus{}, err
	}
	if tr == nil {
		return agentschema.AgentTurnStatus{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent turn not found"}
	}
	s.wakeTurnCancel(turnID)
	return turnStatusDTO(tr), nil
}

func (s *Service) reconcileImages(ctx context.Context, conversationID string) {
	pending, err := s.store.ListReconcilableImagesForConversation(ctx, conversationID)
	if err != nil || len(pending) == 0 {
		return
	}
	var jobIDs []string
	seenJobs := make(map[string]bool)
	for _, row := range pending {
		if row.JobID != nil && *row.JobID != "" && !seenJobs[*row.JobID] {
			seenJobs[*row.JobID] = true
			jobIDs = append(jobIDs, *row.JobID)
		}
	}
	views, _ := s.imageJobs.ResolveGenerateJobViews(ctx, jobIDs)

	for _, row := range pending {
		if row.JobID == nil || *row.JobID == "" {
			msg := "The turn was interrupted before this image was queued."
			_, _ = s.store.SettleImage(ctx, row.ID, "failed", nil, &msg, nil)
			continue
		}
		view := views[*row.JobID]
		if view == nil {
			msg := "The image job is no longer available."
			_, _ = s.store.SettleImage(ctx, row.ID, "failed", nil, &msg, nil)
			continue
		}
		if ijstore.ActiveStatuses[view.Status] {
			continue
		}
		imgID := extractJobImageID(view)
		if (view.Status == "success" || view.Status == "partial_failure") && imgID != "" {
			_, _ = s.store.SettleImage(ctx, row.ID, "succeeded", &imgID, nil, nil)
		} else if view.Status == "cancelled" {
			_, _ = s.store.SettleImage(ctx, row.ID, "cancelled", nil, nil, nil)
		} else {
			errTxt := fmt.Sprintf("The image job ended with status %s.", view.Status)
			if view.Error != nil && *view.Error != "" {
				errTxt = *view.Error
			} else if view.Message != nil && *view.Message != "" {
				errTxt = *view.Message
			}
			_, _ = s.store.SettleImage(ctx, row.ID, "failed", nil, &errTxt, nil)
		}
	}
}

func imageRefDTO(row agentstore.ImageRecord) agentschema.AgentImageRef {
	deleted := row.Status == "succeeded" && (row.ImageID == nil || *row.ImageID == "")
	idCopy := row.ID
	turnIDCopy := row.TurnID
	return agentschema.AgentImageRef{
		RefLabel:    row.RefLabel,
		RoundNo:     row.RoundNo,
		ImageIndex:  row.ImageIndex,
		Role:        row.Role,
		ImageID:     row.ImageID,
		Filename:    row.Filename,
		JobID:       row.JobID,
		ItemID:      row.ItemID,
		Prompt:      row.Prompt,
		Mode:        row.Mode,
		Status:      row.Status,
		Error:       row.Error,
		Deleted:     deleted,
		MessageID:   row.MessageID,
		ImageRefID:  &idCopy,
		TurnID:      &turnIDCopy,
		PathRoundNo: row.PathRoundNo,
	}
}

func overlayBlocks(blocks []map[string]any, imagesByLabel map[string]agentstore.ImageRecord) []map[string]any {
	out := make([]map[string]any, len(blocks))
	for i, blk := range blocks {
		if t, _ := blk["type"].(string); t == "image_task" {
			if rl, _ := blk["ref_label"].(string); rl != "" {
				if row, ok := imagesByLabel[rl]; ok {
					upd := maps.Clone(blk)
					upd["status"] = row.Status
					upd["image_id"] = row.ImageID
					upd["filename"] = row.Filename
					upd["error"] = row.Error
					if row.JobID != nil && *row.JobID != "" {
						upd["job_id"] = row.JobID
					}
					upd["deleted"] = row.Status == "succeeded" && (row.ImageID == nil || *row.ImageID == "")
					upd["path_round_no"] = row.PathRoundNo
					out[i] = upd
					continue
				}
			}
		}
		out[i] = blk
	}
	return out
}

// GetConversationDetail sweeps stale turns, reconciles pending images, and returns branch-aware conversation history.
func (s *Service) GetConversationDetail(ctx context.Context, conversationID string, beforeSeq *int, limit int) (agentschema.AgentConversationDetail, error) {
	if limit <= 0 {
		limit = DefaultDetailLimit
	}
	limit = max(1, min(limit, MaxDetailLimit))

	_, _ = s.store.SweepStaleTurns(ctx)
	conv, err := s.store.GetConversation(ctx, conversationID)
	if err != nil {
		return agentschema.AgentConversationDetail{}, err
	}
	if conv == nil {
		return agentschema.AgentConversationDetail{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent conversation not found"}
	}
	s.reconcileImages(ctx, conversationID)

	snap, err := s.store.BranchSnapshot(ctx, conversationID, beforeSeq, limit+1)
	if err != nil {
		return agentschema.AgentConversationDetail{}, err
	}
	if snap == nil {
		return agentschema.AgentConversationDetail{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent conversation not found"}
	}

	messages := snap.Messages
	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[1:]
	}
	msgIDSet := make(map[string]bool, len(messages))
	for _, m := range messages {
		msgIDSet[m.ID] = true
	}

	var imageRows []agentstore.ImageRecord
	byLabel := make(map[string]agentstore.ImageRecord)
	for _, ir := range snap.Images {
		if msgIDSet[ir.MessageID] {
			imageRows = append(imageRows, ir)
			byLabel[ir.RefLabel] = ir
		}
	}

	for i := range messages {
		messages[i].Blocks = overlayBlocks(messages[i].Blocks, byLabel)
	}
	imageRefs := make([]agentschema.AgentImageRef, len(imageRows))
	for i, ir := range imageRows {
		imageRefs[i] = imageRefDTO(ir)
	}

	var activeTurn *agentschema.AgentActiveTurn
	if snap.Conversation.ActiveTurnID != nil && *snap.Conversation.ActiveTurnID != "" {
		if tr, terr := s.store.GetTurn(ctx, *snap.Conversation.ActiveTurnID); terr == nil && tr != nil {
			activeTurn = &agentschema.AgentActiveTurn{
				ID:      tr.ID,
				Status:  tr.Status,
				RoundNo: tr.RoundNo,
			}
		}
	}

	return agentschema.AgentConversationDetail{
		Conversation: snap.Conversation,
		Messages:     messages,
		ImageRefs:    imageRefs,
		ActiveTurn:   activeTurn,
		HasMore:      hasMore,
		Branches:     snap.Branches,
	}, nil
}

// SelectBranch switches selected_turn_id when expected_revision matches (else 409/404).
func (s *Service) SelectBranch(ctx context.Context, conversationID string, req agentschema.AgentBranchSelectRequest) (agentschema.AgentConversationDetail, error) {
	found, err := s.store.SelectBranch(ctx, conversationID, req.SelectedTurnID, req.ExpectedRevision)
	if err != nil {
		if errors.Is(err, agentstore.ErrTurnConflict) {
			return agentschema.AgentConversationDetail{}, &coreerrors.DomainError{Status: http.StatusConflict, Detail: stripSentinelPrefix(err.Error()), Err: err}
		}
		return agentschema.AgentConversationDetail{}, err
	}
	if !found {
		return agentschema.AgentConversationDetail{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent conversation not found"}
	}
	return s.GetConversationDetail(ctx, conversationID, nil, DefaultDetailLimit)
}
