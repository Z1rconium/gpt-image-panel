package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
)

func TestShutdownSerializesAdmissionRegistration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, settings, _, _, _, svc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
	configureMockAgentSettings(t, settings)
	ctx := context.Background()
	loaded, err := settings.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	loaded.AIAssistant.AgentWebSearchEnabled = true
	loaded.AIAssistant.AgentWebSearchSupp = true
	for idx := range loaded.Presets {
		loaded.Presets[idx].APIPath = "/v1/responses"
	}
	if err := settings.SaveAIAssistantSettings(ctx, loaded.AIAssistant); err != nil {
		t.Fatal(err)
	}
	if err := settings.ReplaceSettings(ctx, loaded, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	conv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Lifecycle"})
	if err != nil {
		t.Fatal(err)
	}

	registerEntered := make(chan struct{})
	releaseRegister := make(chan struct{})
	executeEntered := make(chan struct{})
	releaseExecute := make(chan struct{})
	var registerOnce, executeOnce sync.Once
	svc.admissionBeforeRegister = func() {
		registerOnce.Do(func() { close(registerEntered) })
		<-releaseRegister
	}
	svc.admissionBeforeExecute = func() {
		executeOnce.Do(func() { close(executeEntered) })
		<-releaseExecute
	}
	allow := true
	firstResult := make(chan error, 1)
	go func() {
		_, startErr := svc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
			ClientTurnID: "lifecycle-first", Text: "search and draw", Action: "continue", AllowImageTools: &allow,
			ImageParams: agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		})
		firstResult <- startErr
	}()
	select {
	case <-registerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("admission did not reach registration barrier")
	}

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	waitResult := make(chan error, 1)
	go func() { waitResult <- svc.WaitAdmissions(waitCtx) }()
	select {
	case err := <-waitResult:
		t.Fatalf("WaitAdmissions returned while registration was paused: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseRegister)
	select {
	case <-executeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("registered admission did not reach execution barrier")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		svc.mu.Lock()
		closing := svc.closing
		svc.mu.Unlock()
		if closing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shutdown did not close the admission gate")
		}
		time.Sleep(time.Millisecond)
	}
	secondCtx, cancelSecond := context.WithTimeout(ctx, time.Second)
	defer cancelSecond()
	_, secondErr := svc.StartTurn(secondCtx, conv.ID, agentschema.AgentTurnRequest{ClientTurnID: "lifecycle-second", Text: "new turn"})
	var domain *coreerrors.DomainError
	if !errors.As(secondErr, &domain) || domain.Status != http.StatusServiceUnavailable {
		t.Fatalf("new admission during shutdown error=%v, want HTTP 503", secondErr)
	}
	select {
	case err := <-waitResult:
		t.Fatalf("WaitAdmissions returned before registered admission finished: %v", err)
	default:
	}
	close(releaseExecute)
	select {
	case <-firstResult:
		// The deterministic capability conflict rejects the first turn without
		// spawning a model run; lifecycle drainage is what this test asserts.
	case <-time.After(5 * time.Second):
		t.Fatal("first admission did not finish")
	}
	select {
	case err := <-waitResult:
		if err != nil {
			t.Fatalf("WaitAdmissions: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitAdmissions did not drain the registered admission")
	}
}

func TestShutdownCancelsRunsAfterAdmissionTimeout(t *testing.T) {
	_, _, _, _, _, svc := seedAgentServiceEnv(t, 1)
	svc.admissionsWG.Add(1)
	defer svc.admissionsWG.Done()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := svc.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown error=%v, want context canceled", err)
	}
	if svc.runCtx.Err() == nil {
		t.Fatal("active runs were not signaled after admission drain timeout")
	}
}

func TestFinalizeDeadlineBoundsBlockedFinalizer(t *testing.T) {
	f := newAgentEnqueueFixture(t, "owner-finalize-deadline")
	run := f.run
	run.finalizeTimeout = 40 * time.Millisecond
	entered := make(chan struct{})
	hookErr := make(chan error, 1)
	run.beforeFinalize = func(ctx context.Context) {
		close(entered)
		<-ctx.Done()
		hookErr <- ctx.Err()
	}
	done := make(chan struct{})
	started := time.Now()
	go func() {
		run.finalize("interrupted", "lifecycle test")
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("finalizer did not reach test barrier")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("finalizer ignored its deadline")
	}
	if elapsed := time.Since(started); elapsed < 30*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("finalizer elapsed=%s, want approximately 40ms", elapsed)
	}
	if err := <-hookErr; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("finalizer hook error=%v, want DeadlineExceeded", err)
	}
	_, _ = f.store.FinishTurn(context.Background(), f.turn.ID, "interrupted", nil, nil, nil, nil)
}
