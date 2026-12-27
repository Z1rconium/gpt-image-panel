package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

type agentCancellationFixture struct {
	svc            *Service
	store          *agentstore.Store
	gallery        *gallerystore.Store
	jobs           *ijstore.Store
	conversationID string
	turn           *agentstore.TurnRecord
	image          *agentstore.ImageRecord
	run            *RunContext
	req            *generation.GenerateRequest
	owner          string
}

func newAgentCancellationFixture(t *testing.T, owner string, poolOpts ...httpx.PoolOption) *agentCancellationFixture {
	t.Helper()
	ctx := context.Background()
	_, settings, store, gallery, jobs, svc := seedAgentServiceEnvWithPool(t, 4, poolOpts...)
	configureMockAgentSettings(t, settings)
	conv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Authoritative cancellation"})
	if err != nil {
		t.Fatal(err)
	}
	turn, created, err := store.CreateTurn(ctx, conv.ID, agentstore.CreateTurnParams{
		ClientTurnID:   "cancel-" + owner,
		Text:           "make a tiny pixel cat",
		Model:          "gpt-4o",
		ImageParams:    map[string]any{"size": "auto", "quality": "auto", "output_format": "png"},
		LeaseExpiresAt: "2999-01-01T00:00:00Z",
		Action:         "continue",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("expected a new turn")
	}
	claimed, err := store.ClaimTurn(ctx, turn.ID, owner, time.Now().UTC().Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("claim turn: claimed=%v err=%v", claimed, err)
	}
	turn, err = store.GetTurn(ctx, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	run := newRunContext(svc, turn, owner, make(chan struct{}))
	image, err := store.InsertPendingOutputImage(
		ctx, conv.ID, turn.ID, turn.AssistantMessageID, turn.RoundNo,
		"item-1", "a tiny pixel cat", "generate", &owner,
	)
	if err != nil {
		t.Fatal(err)
	}
	req, err := generation.NormalizeGenerateRequest(&generation.GenerateRequest{
		Prompt: "a tiny pixel cat", Size: "auto", Quality: "auto", OutputFormat: "png",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	return &agentCancellationFixture{
		svc: svc, store: store, gallery: gallery, jobs: jobs,
		conversationID: conv.ID, turn: turn, image: image, run: run, req: req, owner: owner,
	}
}

func (f *agentCancellationFixture) imageRow(t *testing.T) *agentstore.ImageRecord {
	t.Helper()
	row, err := f.store.GetImageByLabel(context.Background(), f.conversationID, f.image.RefLabel)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil {
		t.Fatal("image row disappeared")
	}
	return row
}

func (f *agentCancellationFixture) trackImageBlock(t *testing.T, jobID string) {
	t.Helper()
	f.image = f.imageRow(t)
	if err := f.run.events.UpsertBlock(context.Background(), map[string]any{
		"id":          "image-block-" + f.owner,
		"type":        "image_task",
		"ref_label":   f.image.RefLabel,
		"job_id":      jobID,
		"status":      "pending",
		"stage":       "queued",
		"error":       nil,
		"image_id":    nil,
		"filename":    nil,
		"item_id":     "item-1",
		"prompt":      "a tiny pixel cat",
		"mode":        "generate",
		"source_refs": []string{},
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *agentCancellationFixture) imageBlock(t *testing.T) map[string]any {
	t.Helper()
	for _, block := range f.run.events.BlocksSnapshot() {
		if block["type"] == "image_task" && block["ref_label"] == f.image.RefLabel {
			return block
		}
	}
	t.Fatal("image task block not found")
	return nil
}

func (f *agentCancellationFixture) addGalleryImage(t *testing.T) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(makeSampleJPEGB64(t))
	if err != nil {
		t.Fatal(err)
	}
	imageID := "gallery-" + f.owner
	entry, err := f.gallery.AddToGallery(
		context.Background(), raw, imageID, "a tiny pixel cat", "auto", imageID+".jpg", nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	return entry.ID
}

func (f *agentCancellationFixture) linkJob(t *testing.T, status, imageID string) string {
	t.Helper()
	ctx := context.Background()
	jobID := "job-" + f.owner
	operation := "generation"
	job := &ijstore.JobRecord{
		JobID: jobID, Status: status, Operation: &operation,
		AgentTurnID: &f.turn.ID, AgentConversationID: &f.conversationID,
	}
	if imageID != "" {
		job.ImageID = &imageID
	}
	if _, _, err := f.jobs.UpsertGenerateJobGuarded(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetImageJob(ctx, f.image.ID, jobID, &f.owner); err != nil {
		t.Fatal(err)
	}
	f.trackImageBlock(t, jobID)
	return jobID
}

func (f *agentCancellationFixture) requireReconcilable(t *testing.T) {
	t.Helper()
	rows, err := f.store.ListReconcilableImagesForConversation(context.Background(), f.conversationID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == f.image.ID {
			return
		}
	}
	t.Fatalf("image row %s is not reconcilable: %+v", f.image.ID, rows)
}

type agentCancellationJobStub struct {
	resolve func(context.Context, string) (*generation.GenerateJobStatus, error)
	cancel  func(context.Context, string) error
}

func (s *agentCancellationJobStub) ResolveGenerateJobView(ctx context.Context, jobID string) (*generation.GenerateJobStatus, error) {
	return s.resolve(ctx, jobID)
}

func (s *agentCancellationJobStub) CancelJob(ctx context.Context, jobID string) error {
	return s.cancel(ctx, jobID)
}

func TestCancelPendingImagesAlreadySuccessfulJobPreservesSuccess(t *testing.T) {
	f := newAgentCancellationFixture(t, "already-success")
	imageID := f.addGalleryImage(t)
	jobID := f.linkJob(t, "success", imageID)

	// The real CancelJob would return a conflict for this terminal job. The
	// authoritative pre-read must instead map its existing success directly.
	if err := f.run.tools.CancelPendingImages(context.Background()); err != nil {
		t.Fatalf("CancelPendingImages: %v", err)
	}
	row := f.imageRow(t)
	if row.Status != "succeeded" || row.ImageID == nil || *row.ImageID != imageID {
		t.Fatalf("successful job was not preserved: %+v", row)
	}
	job, err := f.jobs.GetGenerateJob(context.Background(), jobID)
	if err != nil || job == nil || job.Status != "success" {
		t.Fatalf("authoritative job changed: job=%+v err=%v", job, err)
	}
	block := f.imageBlock(t)
	if block["status"] != "succeeded" || block["stage"] != "completed" || block["image_id"] != imageID {
		t.Fatalf("UI block does not reflect success: %+v", block)
	}
}

func TestCancelPendingImagesFailureLeavesRowReconcilable(t *testing.T) {
	f := newAgentCancellationFixture(t, "cancel-error")
	_ = f.linkJob(t, "running", "")
	cancelErr := errors.New("injected cancellation failure")
	f.run.tools.cancellationJobs = &agentCancellationJobStub{
		resolve: f.svc.imageJobs.ResolveGenerateJobView,
		cancel: func(context.Context, string) error {
			return cancelErr
		},
	}

	if err := f.run.tools.CancelPendingImages(context.Background()); !errors.Is(err, cancelErr) {
		t.Fatalf("cancellation error = %v, want injected error", err)
	}
	if row := f.imageRow(t); row.Status != "pending" {
		t.Fatalf("uncertain row was forced to %q: %+v", row.Status, row)
	}
	if block := f.imageBlock(t); block["status"] != "pending" {
		t.Fatalf("uncertain UI block was forced to %+v", block)
	}
	if _, err := f.store.FinishTurn(context.Background(), f.turn.ID, "cancelled", nil, nil, nil, &f.owner); err != nil {
		t.Fatal(err)
	}
	f.requireReconcilable(t)
}

func TestCancelPendingImagesCancellationSettlementRace(t *testing.T) {
	f := newAgentCancellationFixture(t, "settlement-race")
	jobID := f.linkJob(t, "running", "")
	imageID := f.addGalleryImage(t)
	resolveCalls := 0
	cancelCalls := 0
	f.run.tools.cancellationJobs = &agentCancellationJobStub{
		resolve: func(ctx context.Context, id string) (*generation.GenerateJobStatus, error) {
			resolveCalls++
			return f.svc.imageJobs.ResolveGenerateJobView(ctx, id)
		},
		cancel: func(ctx context.Context, id string) error {
			cancelCalls++
			// Simulate the provider winning the race while cancellation is in
			// flight. The post-cancel read must observe this success.
			job, err := f.jobs.GetGenerateJob(ctx, id)
			if err != nil {
				return err
			}
			if job == nil {
				return errors.New("racing job disappeared")
			}
			job.Status = "success"
			job.ImageID = &imageID
			job.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			_, written, err := f.jobs.UpsertGenerateJobGuarded(ctx, job)
			if err != nil {
				return err
			}
			if !written {
				return errors.New("racing success write was fenced")
			}
			return nil
		},
	}

	if err := f.run.tools.CancelPendingImages(context.Background()); err != nil {
		t.Fatalf("CancelPendingImages: %v", err)
	}
	if resolveCalls != 2 || cancelCalls != 1 {
		t.Fatalf("resolve calls=%d cancel calls=%d, want 2 and 1", resolveCalls, cancelCalls)
	}
	row := f.imageRow(t)
	if row.Status != "succeeded" || row.ImageID == nil || *row.ImageID != imageID || row.JobID == nil || *row.JobID != jobID {
		t.Fatalf("race outcome was not authoritative success: %+v", row)
	}
	if block := f.imageBlock(t); block["status"] != "succeeded" || block["image_id"] != imageID {
		t.Fatalf("race UI block was not settled from success: %+v", block)
	}
}

func TestCancelPendingImagesBlockedLocalProviderReconcilesSuccess(t *testing.T) {
	providerStarted := make(chan struct{})
	providerRelease := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	jpegB64 := makeSampleJPEGB64(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" {
			http.NotFound(w, r)
			return
		}
		startOnce.Do(func() { close(providerStarted) })
		<-providerRelease
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": jpegB64}}})
	}))
	defer srv.Close()
	releaseProvider := func() { releaseOnce.Do(func() { close(providerRelease) }) }

	f := newAgentCancellationFixture(t, "blocked-provider", httpx.WithTestOrigins(srv.URL, srv.URL))
	f.req.OutputFormat = "jpeg"
	dispCtx, dispCancel := context.WithCancel(context.Background())
	dispDone := make(chan error, 1)
	go func() { dispDone <- f.svc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-cancel-blocked-provider") }()
	defer func() {
		releaseProvider()
		dispCancel()
		select {
		case <-dispDone:
		case <-time.After(5 * time.Second):
			t.Error("image dispatcher did not stop")
		}
	}()

	resp, err := f.svc.imageJobs.QueueAgentGeneration(
		context.Background(), f.req, nil, f.turn.ID, f.conversationID, f.run.linkImageJob(f.image.ID),
	)
	if err != nil {
		t.Fatal(err)
	}
	f.trackImageBlock(t, resp.JobID)
	select {
	case <-providerStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("local mock provider was not called")
	}

	cancelErr := errors.New("injected cancellation failure with provider blocked")
	f.run.tools.cancellationJobs = &agentCancellationJobStub{
		resolve: f.svc.imageJobs.ResolveGenerateJobView,
		cancel: func(context.Context, string) error {
			return cancelErr
		},
	}
	if err := f.run.tools.CancelPendingImages(context.Background()); !errors.Is(err, cancelErr) {
		t.Fatalf("cancellation error = %v, want injected error", err)
	}
	if row := f.imageRow(t); row.Status != "pending" {
		t.Fatalf("blocked provider row was forced to %q", row.Status)
	}
	if _, err := f.store.FinishTurn(context.Background(), f.turn.ID, "cancelled", nil, nil, nil, &f.owner); err != nil {
		t.Fatal(err)
	}
	f.requireReconcilable(t)

	// Let the already-running local provider finish successfully. Reconciliation
	// must now preserve that authoritative result instead of skipping a row that
	// was incorrectly marked cancelled during the failed cancellation call.
	releaseProvider()
	deadline := time.Now().Add(15 * time.Second)
	var job *ijstore.JobRecord
	for {
		job, err = f.jobs.GetGenerateJob(context.Background(), resp.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if job != nil && !ijstore.ActiveStatuses[job.Status] {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("local provider job did not settle: %+v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.Status != "success" {
		t.Fatalf("local provider job status=%q, want success: %+v", job.Status, job)
	}
	f.svc.reconcileImages(context.Background(), f.conversationID)
	row := f.imageRow(t)
	jobView := job.ToGenerateJobStatus()
	wantImageID := extractJobImageID(&jobView)
	if row.Status != "succeeded" || wantImageID == "" || row.ImageID == nil || *row.ImageID != wantImageID {
		t.Fatalf("reconciled row=%+v, want authoritative image %q", row, wantImageID)
	}
}
