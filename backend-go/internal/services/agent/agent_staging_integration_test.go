package agent

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
)

func TestAgentEditStagingReservationHandsOffAtomically(t *testing.T) {
	f := newAgentEnqueueFixture(t, "owner-staging")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pngBytes, err := base64.StdEncoding.DecodeString(samplePNGB64)
	if err != nil {
		t.Fatal(err)
	}
	galleryID := "agent-staging-source"
	if _, err := f.svc.gallery.AddToGallery(context.Background(), pngBytes, galleryID, "source", "auto", "agent-staging-source.png", nil); err != nil {
		t.Fatalf("add gallery source: %v", err)
	}
	ref := agentstore.ImageRecord{ImageID: &galleryID, RefLabel: "gallery-source"}
	block := map[string]any{
		"id": "agent-staging-block", "type": "image_task", "ref_label": f.image.RefLabel, "status": "pending",
	}
	te := NewToolExecutor(f.run)
	errCh := make(chan error, 1)
	go func() {
		_, _, runErr := te.runImage(ctx, BatchImage{ID: "one", Prompt: "cat"}, *f.image, []agentstore.ImageRecord{ref}, block)
		errCh <- runErr
	}()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Error("Agent runImage did not stop after cancellation")
		}
	}
	defer stop()

	var jobID string
	deadline := time.Now().Add(5 * time.Second)
	for jobID == "" && time.Now().Before(deadline) {
		jobs, listErr := f.jobs.ListGenerateJobs(context.Background(), nil, 100, 0, "", "")
		if listErr == nil && len(jobs) == 1 {
			jobID = jobs[0].JobID
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if jobID == "" {
		t.Fatal("Agent edit was not enqueued")
	}

	var formalBytes, preRows int64
	if err := f.database.Read(context.Background(), func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(context.Background(), `SELECT byte_count FROM edit_source_reservations WHERE job_id = ?`, jobID).Scan(&formalBytes); err != nil {
			return err
		}
		return conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM edit_source_reservations WHERE job_id LIKE 'upload-%'`).Scan(&preRows)
	}); err != nil {
		t.Fatalf("read handoff reservations: %v", err)
	}
	if preRows != 0 {
		t.Fatalf("pre-enqueue reservation rows remain after handoff: %d", preRows)
	}
	units, err := f.jobs.GetUnitsForParent(context.Background(), jobID)
	if err != nil || len(units) != 1 {
		t.Fatalf("get enqueued units: len=%d err=%v", len(units), err)
	}
	var expectedBytes int64
	sources := make([]imagejobs.EditImageSource, 0, len(units[0].EditSources))
	for _, raw := range units[0].EditSources {
		src := imagejobs.EditSourceFromPayload(raw)
		expectedBytes += src.ByteSize
		sources = append(sources, src)
	}
	defer func() {
		_ = f.svc.imageJobs.CancelJob(context.Background(), jobID)
		imagejobs.CleanupEditSources(sources)
		_, _ = f.store.FinishTurn(context.Background(), f.turn.ID, "interrupted", nil, nil, nil, nil)
	}()
	if formalBytes <= 0 || formalBytes != expectedBytes {
		t.Fatalf("formal reservation=%d, staged bytes=%d", formalBytes, expectedBytes)
	}
	linked := f.imageRow(t)
	if linked.JobID == nil || *linked.JobID != jobID {
		t.Fatalf("Agent image link=%v, want %q", linked.JobID, jobID)
	}
	stop()
}

func TestAgentEditReservationSurvivesLinkRollbackUntilCleanup(t *testing.T) {
	f := newAgentEnqueueFixture(t, "owner-staging-rollback")
	ctx := context.Background()
	pngBytes, err := base64.StdEncoding.DecodeString(samplePNGB64)
	if err != nil {
		t.Fatal(err)
	}
	galleryID := "agent-staging-rollback-source"
	if _, err := f.svc.gallery.AddToGallery(ctx, pngBytes, galleryID, "source", "auto", "agent-staging-rollback-source.png", nil); err != nil {
		t.Fatal(err)
	}
	reservation, err := f.svc.imageJobs.AcquireEditUploadReservation(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	src, err := f.svc.imageJobs.ReadGalleryEditSource(ctx, galleryID, nil, reservation)
	if err != nil {
		reservation.Release()
		t.Fatal(err)
	}
	defer func() {
		imagejobs.CleanupEditSources([]imagejobs.EditImageSource{src})
		reservation.Release()
	}()

	editReq, err := generation.NormalizeEditRequest(&generation.EditRequest{GenerateRequest: *f.req}, "")
	if err != nil {
		t.Fatal(err)
	}
	wrongRun := newRunContext(f.svc, f.turn, "owner-wrong-staging", make(chan struct{}))
	_, err = f.svc.imageJobs.QueueAgentEdit(
		ctx,
		editReq,
		&imagejobs.EditInputs{Sources: []imagejobs.EditImageSource{src}, UploadReservation: reservation},
		nil,
		f.turn.ID,
		f.conversationID,
		wrongRun.linkImageJob(f.image.ID),
	)
	if !errors.Is(err, agentstore.ErrLeaseLost) {
		t.Fatalf("wrong-owner Agent link error=%v, want ErrLeaseLost", err)
	}
	var reservedBytes, jobs int64
	if readErr := f.database.Read(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `SELECT byte_count FROM edit_source_reservations WHERE job_id = ?`, reservation.ID()).Scan(&reservedBytes); err != nil {
			return err
		}
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM generate_jobs`).Scan(&jobs)
	}); readErr != nil {
		t.Fatalf("pre-enqueue row was not restored by rollback: %v", readErr)
	}
	if reservedBytes != src.ByteSize || jobs != 0 {
		t.Fatalf("after rollback reserved=%d want %d, jobs=%d", reservedBytes, src.ByteSize, jobs)
	}
	imagejobs.CleanupEditSources([]imagejobs.EditImageSource{src})
	reservation.Release()
	var rows int64
	if readErr := f.database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM edit_source_reservations WHERE job_id = ?`, reservation.ID()).Scan(&rows)
	}); readErr != nil {
		t.Fatal(readErr)
	}
	if rows != 0 {
		t.Fatalf("reservation rows after cleanup=%d, want 0", rows)
	}
}
