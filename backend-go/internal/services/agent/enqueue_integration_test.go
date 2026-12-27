package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

type agentEnqueueFixture struct {
	svc            *Service
	store          *agentstore.Store
	jobs           *ijstore.Store
	database       *db.DB
	conversationID string
	turn           *agentstore.TurnRecord
	image          *agentstore.ImageRecord
	run            *RunContext
	req            *generation.GenerateRequest
}

func newAgentEnqueueFixture(t *testing.T, owner string) *agentEnqueueFixture {
	t.Helper()
	ctx := context.Background()
	_, settings, store, _, jobs, svc, database := seedAgentServiceEnvWithDB(t, 4)
	configureMockAgentSettings(t, settings)

	conv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Atomic enqueue"})
	if err != nil {
		t.Fatal(err)
	}
	turn, created, err := store.CreateTurn(ctx, conv.ID, agentstore.CreateTurnParams{
		ClientTurnID:   "atomic-enqueue-" + owner,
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
	if err != nil {
		t.Fatal(err)
	}
	if !claimed {
		t.Fatal("expected to claim turn")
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
		Prompt:       "a tiny pixel cat",
		Size:         "auto",
		Quality:      "auto",
		OutputFormat: "png",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	return &agentEnqueueFixture{
		svc: svc, store: store, jobs: jobs, database: database, conversationID: conv.ID,
		turn: turn, image: image, run: run, req: req,
	}
}

func (f *agentEnqueueFixture) imageRow(t *testing.T) *agentstore.ImageRecord {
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

func TestAgentImageJobLinkCommitsAtomicallyAndSurvivesInterruption(t *testing.T) {
	f := newAgentEnqueueFixture(t, "owner-success")
	ctx := context.Background()

	resp, err := f.svc.imageJobs.QueueAgentGeneration(
		ctx, f.req, nil, f.turn.ID, f.conversationID, f.run.linkImageJob(f.image.ID),
	)
	if err != nil {
		t.Fatal(err)
	}
	if resp.JobID == "" {
		t.Fatal("expected a job ID")
	}
	linked := f.imageRow(t)
	if linked.JobID == nil || *linked.JobID != resp.JobID {
		t.Fatalf("image job link = %v, want %q", linked.JobID, resp.JobID)
	}
	job, err := f.jobs.GetGenerateJob(ctx, resp.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.Status != "queued" || job.AgentTurnID == nil || *job.AgentTurnID != f.turn.ID {
		t.Fatalf("unexpected queued job: %+v", job)
	}

	// Model a hard stop immediately after the enqueue commit: the turn becomes
	// terminal while the already-linked job remains queued.
	if _, err := f.store.FinishTurn(ctx, f.turn.ID, "interrupted", nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.svc.reconcileImages(ctx, f.conversationID)
	after := f.imageRow(t)
	if after.Status != "pending" || after.Error != nil || after.JobID == nil || *after.JobID != resp.JobID {
		t.Fatalf("reconciliation damaged linked pending image: %+v", after)
	}
}

func TestAgentImageJobLinkFailureRollsBackWholeEnqueue(t *testing.T) {
	f := newAgentEnqueueFixture(t, "owner-correct")
	ctx := context.Background()
	wrongRun := newRunContext(f.svc, f.turn, "owner-wrong", make(chan struct{}))

	resp, err := f.svc.imageJobs.QueueAgentGeneration(
		ctx, f.req, nil, f.turn.ID, f.conversationID, wrongRun.linkImageJob(f.image.ID),
	)
	if err == nil {
		t.Fatalf("expected lease failure, got job %+v", resp)
	}
	if !errors.Is(err, agentstore.ErrLeaseLost) {
		t.Fatalf("error = %v, want ErrLeaseLost", err)
	}
	jobs, listErr := f.jobs.ListGenerateJobs(ctx, nil, 100, 0, "", "")
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(jobs) != 0 {
		t.Fatalf("rolled-back enqueue left %d generate_jobs row(s)", len(jobs))
	}
	row := f.imageRow(t)
	if row.JobID != nil || row.Status != "pending" {
		t.Fatalf("rolled-back enqueue changed image row: %+v", row)
	}
}
