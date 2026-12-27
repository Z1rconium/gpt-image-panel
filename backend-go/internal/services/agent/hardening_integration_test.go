package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
)

func TestStartTurnRejectsWebSearchWithExplicitImageTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, settings, store, _, _, svc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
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
	conv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Capability conflict"})
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	_, err = svc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID:    "search-image-conflict",
		Text:            "search and draw",
		ImageParams:     agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:          "continue",
		AllowImageTools: &allow,
	})
	var domain *coreerrors.DomainError
	if !errors.As(err, &domain) || domain.Status == 0 {
		t.Fatalf("expected a domain rejection, got %v", err)
	}
	if domain.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (error %v)", domain.Status, err)
	}
	existing, getErr := store.GetTurnByClientID(ctx, conv.ID, "search-image-conflict")
	if getErr != nil {
		t.Fatal(getErr)
	}
	if existing != nil {
		t.Fatalf("rejected capability combination created turn %+v", existing)
	}
}

func TestStartTurnRateLimitReturns429ButReplayStillSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	cfgStore, settings, store, _, _, svc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
	next := *cfgStore.Load()
	next.AgentMaxTurnsPerIPPerMinute = 1
	next.AgentMaxTrackedImageCostUSDPerDay = 0
	cfgStore.Swap(&next)
	configureMockAgentSettings(t, settings)
	ctx := context.Background()
	const clientIP = "203.0.113.20"
	firstConv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Rate first"})
	if err != nil {
		t.Fatal(err)
	}
	first, created, err := store.CreateTurn(ctx, firstConv.ID, agentstore.CreateTurnParams{
		ClientTurnID: "rate-first", Text: "hello", Model: "gpt-4o",
		ImageParams:    map[string]any{"size": "auto", "quality": "auto", "output_format": "png"},
		LeaseExpiresAt: "2999-01-01T00:00:00Z", Action: "continue", ClientIP: clientIP,
	})
	if err != nil || !created {
		t.Fatalf("seed first turn: created=%v err=%v", created, err)
	}
	replayed, err := svc.StartTurn(ctx, firstConv.ID, agentschema.AgentTurnRequest{ClientTurnID: "rate-first"}, clientIP)
	if err != nil || !replayed.Replayed || replayed.TurnID != first.ID {
		t.Fatalf("replay after limit: accepted=%+v err=%v", replayed, err)
	}

	secondConv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Rate second"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.StartTurn(ctx, secondConv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "rate-second",
		Text:         "hello",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	}, clientIP)
	var domain *coreerrors.DomainError
	if !errors.As(err, &domain) || domain.Status != http.StatusTooManyRequests {
		t.Fatalf("rate-limit error = %v, want HTTP 429", err)
	}
	if !errors.Is(err, agentstore.ErrAdmissionRateLimit) {
		t.Fatalf("rate-limit error does not preserve sentinel: %v", err)
	}
}

func TestToolCallCapRejectsNinthDuringParserIngestion(t *testing.T) {
	var modelCalls atomic.Int32
	var imageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			call := modelCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if call > 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{}})
				return
			}
			output := make([]any, 0, MaxToolCallsPerRound+1)
			for idx := 0; idx < MaxToolCallsPerRound+1; idx++ {
				output = append(output, map[string]any{
					"id":        fmt.Sprintf("fc_%d", idx),
					"type":      "function_call",
					"call_id":   fmt.Sprintf("call_%d", idx),
					"name":      "generate_image_batch",
					"arguments": `{"images":[{"id":"one","prompt":"cat"}]}`,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": output})
		case "/v1/images/generations":
			imageCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": samplePNGB64}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	_, settings, _, _, _, svc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
	configureMockAgentSettings(t, settings)
	dispCtx, dispCancel := context.WithCancel(context.Background())
	defer dispCancel()
	go func() { _ = svc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-tool-cap-worker") }()

	ctx := context.Background()
	conv, err := svc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Tool cap"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := svc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "tool-cap",
		Text:         "draw",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	streamCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := svc.StreamTurnEvents(streamCtx, accepted.TurnID, 0, "127.0.0.1", rec); err != nil {
		t.Fatal(err)
	}
	if imageCalls.Load() != 0 || modelCalls.Load() != 1 {
		t.Errorf("model calls = %d, image calls = %d; want 1 and 0", modelCalls.Load(), imageCalls.Load())
	}
	// F7 rejects the ninth call while ingesting the model frame, before any
	// runner-side BeginCall or image execution. The parser boundary tests also
	// cover the accepted exact-eight case.
	if got := strings.Count(rec.Body.String(), `"type":"batch_params"`); got != 0 {
		t.Errorf("BeginCall blocks = %d, want 0; SSE=%s", got, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "too many tool calls") {
		t.Errorf("parser cap error missing; SSE=%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "event: turn.failed") {
		t.Errorf("tool-cap violation did not fail the turn; SSE=%s", rec.Body.String())
	}
}
