package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
)

func TestExecuteTurnEarlyReturnReleasesActiveCapacity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer srv.Close()

	_, settings, store, _, _, svc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
	configureMockAgentSettings(t, settings)
	ctx := context.Background()

	// Simulate four admitted runners losing the claim race. Each one takes the
	// early return before the old cleanup defer had been installed.
	for i := 0; i < 4; i++ {
		conv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: fmt.Sprintf("Claim race %d", i)})
		if err != nil {
			t.Fatal(err)
		}
		turn, created, err := store.CreateTurn(ctx, conv.ID, agentstore.CreateTurnParams{
			ClientTurnID:   fmt.Sprintf("claim-race-%d", i),
			Text:           "hello",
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
		claimed, err := store.ClaimTurn(ctx, turn.ID, "another-worker", time.Now().UTC().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if !claimed {
			t.Fatal("expected the competing worker to claim the turn")
		}
		svc.mu.Lock()
		svc.activeTurns[turn.ID] = true
		svc.mu.Unlock()
		svc.executeTurn(ctx, turn.ID)
	}

	svc.mu.Lock()
	stale := len(svc.activeTurns)
	svc.mu.Unlock()

	conv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "After claim races"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, startErr := svc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "after-claim-races",
		Text:         "hello",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if startErr == nil {
		rec := httptest.NewRecorder()
		streamCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := svc.StreamTurnEvents(streamCtx, accepted.TurnID, 0, "127.0.0.1", rec); err != nil {
			t.Fatalf("stream after early returns: %v; SSE=%s", err, rec.Body.String())
		}
	}
	if stale != 0 {
		t.Errorf("early returns leaked %d activeTurns slots", stale)
	}
	if startErr != nil {
		t.Fatalf("start after four early returns failed: %v", startErr)
	}
}
