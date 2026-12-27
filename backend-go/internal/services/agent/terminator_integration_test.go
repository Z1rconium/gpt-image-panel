package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
)

func TestAgentNonStreamInvalidStatusNeverExecutesImageTools(t *testing.T) {
	for _, status := range []string{"", "failed"} {
		name := status
		if name == "" {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			var modelCalls atomic.Int32
			var imageCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/responses":
					call := modelCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if call > 1 {
						// Let a regression terminate quickly so the test can report the
						// unexpected image call instead of exhausting the round budget.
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
						return
					}
					body := map[string]any{
						"output": []any{map[string]any{
							"id":        "fc_1",
							"type":      "function_call",
							"call_id":   "call_1",
							"name":      "generate_image_batch",
							"arguments": `{"images":[{"id":"one","prompt":"a tiny pixel cat"}]}`,
						}},
					}
					if status != "" {
						body["status"] = status
					}
					_ = json.NewEncoder(w).Encode(body)
				case "/v1/images/generations":
					imageCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": []any{map[string]any{"b64_json": samplePNGB64}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			_, st, _, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
			configureMockAgentSettings(t, st)
			dispCtx, dispCancel := context.WithCancel(context.Background())
			defer dispCancel()
			go func() { _ = agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-terminator-worker") }()

			ctx := context.Background()
			conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Terminator"})
			if err != nil {
				t.Fatal(err)
			}
			acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
				ClientTurnID: "terminator-" + name,
				Text:         "make a cat",
				ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
				Action:       "continue",
			})
			if err != nil {
				t.Fatal(err)
			}

			rec := httptest.NewRecorder()
			streamCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := agSvc.StreamTurnEvents(streamCtx, acc.TurnID, 0, "127.0.0.1", rec); err != nil {
				t.Fatal(err)
			}
			if imageCalls.Load() != 0 {
				t.Fatalf("invalid status %q executed %d image job(s); SSE=%s", status, imageCalls.Load(), rec.Body.String())
			}
			if modelCalls.Load() != 1 {
				t.Fatalf("invalid status %q caused %d model calls, want 1", status, modelCalls.Load())
			}
			if !strings.Contains(rec.Body.String(), "event: turn.failed") {
				t.Fatalf("invalid status %q did not fail the turn; SSE=%s", status, rec.Body.String())
			}
		})
	}
}

func TestAgentStreamInvalidTerminatorNeverExecutesImageTools(t *testing.T) {
	tests := []struct {
		name              string
		status            string
		malformedPrefix   bool
		incompleteDetails bool
	}{
		{name: "missing_status"},
		{name: "failed_status", status: "failed"},
		{name: "cancelled_status", status: "cancelled"},
		{name: "contradictory_incomplete_details", status: "completed", incompleteDetails: true},
		{name: "malformed_sse", status: "completed", malformedPrefix: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var modelCalls atomic.Int32
			var imageCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/responses":
					call := modelCalls.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					if call > 1 {
						_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
						return
					}
					if tc.malformedPrefix {
						_, _ = fmt.Fprint(w, "data: {not-json}\n\n")
					}
					_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"generate_image_batch\"}}\n\n")
					_, _ = fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"generate_image_batch\",\"arguments\":\"{\\\"images\\\":[{\\\"id\\\":\\\"one\\\",\\\"prompt\\\":\\\"a tiny pixel cat\\\"}]}\"}}\n\n")
					response := map[string]any{}
					if tc.status != "" {
						response["status"] = tc.status
					}
					if tc.incompleteDetails {
						response["incomplete_details"] = map[string]any{"reason": "length"}
					}
					terminal, _ := json.Marshal(map[string]any{"type": "response.completed", "response": response})
					_, _ = fmt.Fprintf(w, "data: %s\n\n", terminal)
				case "/v1/images/generations":
					imageCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": []any{map[string]any{"b64_json": samplePNGB64}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			_, st, _, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
			configureMockAgentSettings(t, st)
			dispCtx, dispCancel := context.WithCancel(context.Background())
			defer dispCancel()
			go func() { _ = agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-stream-terminator-worker") }()

			ctx := context.Background()
			conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Stream terminator"})
			if err != nil {
				t.Fatal(err)
			}
			acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
				ClientTurnID: "stream-terminator-" + tc.name,
				Text:         "make a cat",
				ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
				Action:       "continue",
			})
			if err != nil {
				t.Fatal(err)
			}

			rec := httptest.NewRecorder()
			streamCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := agSvc.StreamTurnEvents(streamCtx, acc.TurnID, 0, "127.0.0.1", rec); err != nil {
				t.Fatal(err)
			}
			if imageCalls.Load() != 0 {
				t.Errorf("invalid stream terminator executed %d image job(s); SSE=%s", imageCalls.Load(), rec.Body.String())
			}
			if modelCalls.Load() != 1 {
				t.Errorf("invalid stream terminator caused %d model calls, want 1", modelCalls.Load())
			}
			if !strings.Contains(rec.Body.String(), "event: turn.failed") {
				t.Errorf("invalid stream terminator did not fail the turn; SSE=%s", rec.Body.String())
			}
		})
	}
}
