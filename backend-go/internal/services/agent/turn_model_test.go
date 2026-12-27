package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func TestDecodeAgentTurnRequestModelField(t *testing.T) {
	base := func(model string) string {
		if model == "" {
			return `{"client_turn_id":"turn-model-1","text":"hello"}`
		}
		return `{"client_turn_id":"turn-model-1","text":"hello","model":` + model + `}`
	}
	req, errs := agentschema.DecodeAgentTurnRequest([]byte(base("")), nil)
	if errs != nil || req.Model != "" {
		t.Fatalf("absent model: req=%+v errs=%v", req, errs)
	}

	req, errs = agentschema.DecodeAgentTurnRequest([]byte(base(`"  "`)), nil)
	if errs != nil || req.Model != "" {
		t.Fatalf("blank model must follow settings: req=%+v errs=%v", req, errs)
	}

	req, errs = agentschema.DecodeAgentTurnRequest([]byte(base(`"  org/model-c  "`)), nil)
	if errs != nil || req.Model != "org/model-c" {
		t.Fatalf("model override: req=%+v errs=%v", req, errs)
	}

	req, errs = agentschema.DecodeAgentTurnRequest([]byte(`{"client_turn_id":"turn-model-1","text":"hi","model":null}`), nil)
	if errs != nil || req.Model != "" {
		t.Fatalf("null model: req=%+v errs=%v", req, errs)
	}

	long := strings.Repeat("m", agentschema.AgentTurnModelMaxChars+1)
	if _, errs = agentschema.DecodeAgentTurnRequest([]byte(base(`"`+long+`"`)), nil); errs == nil {
		t.Fatal("expected a validation error for an over-long model")
	}
	atLimit := strings.Repeat("m", agentschema.AgentTurnModelMaxChars)
	if req, errs = agentschema.DecodeAgentTurnRequest([]byte(base(`"`+atLimit+`"`)), nil); errs != nil || req.Model != atLimit {
		t.Fatalf("model at the limit rejected: errs=%v", errs)
	}

	if _, errs = agentschema.DecodeAgentTurnRequest([]byte(base("123")), nil); errs == nil {
		t.Fatal("expected a validation error for a non-string model")
	}
	if _, errs = agentschema.DecodeAgentTurnRequest([]byte(base(`"bad\u0007model"`)), nil); errs == nil {
		t.Fatal("expected a validation error for control characters in model")
	}
}

// turnModelLog records the model field of every assistant request body.
type turnModelLog struct {
	mu     sync.Mutex
	models []string
}

func (l *turnModelLog) add(body []byte) string {
	var payload map[string]any
	_ = json.Unmarshal(body, &payload)
	model, _ := payload["model"].(string)
	l.mu.Lock()
	l.models = append(l.models, model)
	l.mu.Unlock()
	return model
}

func (l *turnModelLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.models...)
}

func writeCompletedText(t *testing.T, w http.ResponseWriter, text string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "completed",
		"output": []any{map[string]any{
			"id":   "msg_1",
			"type": "message",
			"content": []any{map[string]any{
				"type": "output_text", "text": text, "annotations": []any{},
			}},
		}},
	})
}

func seedAgentModelSettings(t *testing.T, st *settingsstore.Store, agentModel, optimizerModel string) {
	t.Helper()
	ctx := context.Background()
	if err := st.SavePromptOptimizerSettings(ctx, settingsstore.PromptOptimizerSettings{
		Enabled:        true,
		APIURL:         "https://api.example.com/v1/responses",
		APIKey:         "sk-opt",
		Model:          optimizerModel,
		TimeoutSeconds: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{
		Enabled:            true,
		AgentEnabled:       true,
		AgentModel:         agentModel,
		AgentMaxToolRounds: 3,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAgentTurnModelFollowsPrecedenceAndPinsOneTurn(t *testing.T) {
	var log turnModelLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		log.add(raw)
		writeCompletedText(t, w, "hello")
	}))
	defer srv.Close()

	_, st, agStore, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
	seedAgentModelSettings(t, st, "model-agent", "model-default")
	ctx := context.Background()
	before, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}

	conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Turn model"})
	if err != nil {
		t.Fatal(err)
	}

	first, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "turn-model-override",
		Text:         "hello",
		Model:        "  model-override  ",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if err != nil {
		t.Fatalf("StartTurn with override: %v", err)
	}
	waitTurnFinished(t, agSvc, first.TurnID)

	record, err := agStore.GetTurn(ctx, first.TurnID)
	if err != nil || record == nil {
		t.Fatalf("GetTurn: %v", err)
	}
	if record.Model != "model-override" {
		t.Fatalf("turn model = %q, want model-override", record.Model)
	}
	assistant, _ := record.ExecutionSnapshot["assistant"].(map[string]any)
	if got, _ := assistant["model"].(string); got != "model-override" {
		t.Fatalf("snapshot model = %q, want model-override", got)
	}
	if got := log.snapshot(); len(got) != 1 || got[0] != "model-override" {
		t.Fatalf("upstream models = %v, want [model-override]", got)
	}

	// A replay of the same client turn id returns the first admission untouched.
	replay, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "turn-model-override",
		Text:         "hello",
		Model:        "model-other",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replay.Replayed || replay.TurnID != first.TurnID {
		t.Fatalf("replay = %+v, want the first accepted turn", replay)
	}
	if got := log.snapshot(); len(got) != 1 {
		t.Fatalf("replay issued another upstream call: %v", got)
	}
	if record, _ = agStore.GetTurn(ctx, first.TurnID); record == nil || record.Model != "model-override" {
		t.Fatalf("replay rewrote the pinned model: %+v", record)
	}

	// Without an override the agent model wins over the shared optimizer model.
	second, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "turn-model-default",
		Text:         "hello again",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if err != nil {
		t.Fatalf("StartTurn without override: %v", err)
	}
	waitTurnFinished(t, agSvc, second.TurnID)
	if record, _ = agStore.GetTurn(ctx, second.TurnID); record == nil || record.Model != "model-agent" {
		t.Fatalf("fallback turn model = %+v, want model-agent", record)
	}

	// Clearing the agent model falls back to the shared optimizer model.
	if err := st.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{
		Enabled:            true,
		AgentEnabled:       true,
		AgentModel:         "",
		AgentMaxToolRounds: 3,
	}); err != nil {
		t.Fatal(err)
	}
	third, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "turn-model-optimizer",
		Text:         "third",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if err != nil {
		t.Fatalf("StartTurn without agent model: %v", err)
	}
	waitTurnFinished(t, agSvc, third.TurnID)
	if record, _ = agStore.GetTurn(ctx, third.TurnID); record == nil || record.Model != "model-default" {
		t.Fatalf("optimizer fallback model = %+v, want model-default", record)
	}

	// The per-turn override never writes back to the saved settings.
	after, err := st.LoadSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.PromptOptimizer.Model != before.PromptOptimizer.Model {
		t.Fatalf("saved optimizer model changed: %q -> %q", before.PromptOptimizer.Model, after.PromptOptimizer.Model)
	}

	// The recorded turn.started event carries the pinned model too.
	acc := httptest.NewRecorder()
	streamCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := agSvc.StreamTurnEvents(streamCtx, first.TurnID, 0, "127.0.0.1", acc); err != nil {
		t.Fatalf("StreamTurnEvents: %v", err)
	}
	if !strings.Contains(acc.Body.String(), `"model":"model-override"`) {
		t.Fatalf("turn.started event did not carry the pinned model: %s", acc.Body.String())
	}
}

func TestAgentTurnModelPinAppliesToToolContinuation(t *testing.T) {
	var (
		log   turnModelLog
		round atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			raw, _ := io.ReadAll(r.Body)
			log.add(raw)
			w.Header().Set("Content-Type", "application/json")
			if round.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "completed",
					"output": []any{map[string]any{
						"id":        "fc_1",
						"type":      "function_call",
						"call_id":   "call_1",
						"name":      "generate_image_batch",
						"arguments": `{"images":[{"id":"one","prompt":"a tiny pixel cat"}]}`,
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "completed",
				"output": []any{map[string]any{
					"id":   "msg_1",
					"type": "message",
					"content": []any{map[string]any{
						"type": "output_text", "text": "done", "annotations": []any{},
					}},
				}},
			})
		case "/v1/images/generations":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{map[string]any{"b64_json": samplePNGB64}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	_, st, agStore, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
	seedAgentModelSettings(t, st, "model-agent", "model-default")

	ctx := context.Background()
	dispCtx, dispCancel := context.WithCancel(ctx)
	go func() { _ = agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-turn-model-worker") }()
	defer dispCancel()

	conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Continuation"})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "turn-model-continuation",
		Text:         "draw a cat",
		Model:        "model-override",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitTurnFinished(t, agSvc, acc.TurnID)

	models := log.snapshot()
	if len(models) != 2 {
		t.Fatalf("model calls = %v, want 2 (tool round + continuation)", models)
	}
	for _, model := range models {
		if model != "model-override" {
			t.Fatalf("continuation used %q, want the pinned model-override (all: %v)", model, models)
		}
	}
	record, err := agStore.GetTurn(ctx, acc.TurnID)
	if err != nil || record == nil {
		t.Fatalf("GetTurn: %v", err)
	}
	if record.Model != "model-override" {
		t.Fatalf("turn model = %q, want model-override", record.Model)
	}
}

func waitTurnFinished(t *testing.T, svc *Service, turnID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		status, err := svc.GetTurnStatus(ctx, turnID)
		if err == nil && status.Status != "queued" && status.Status != "running" {
			if status.Status != "completed" {
				t.Fatalf("turn %s finished as %q (%v)", turnID, status.Status, status.ErrorMessage)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("turn %s did not finish: %+v", turnID, status)
		case <-time.After(20 * time.Millisecond):
		}
	}
}
