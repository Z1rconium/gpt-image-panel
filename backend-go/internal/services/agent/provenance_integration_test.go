package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
)

type provenanceRequestLog struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (l *provenanceRequestLog) add(body []byte) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bodies = append(l.bodies, append([]byte(nil), body...))
	return len(l.bodies)
}

func (l *provenanceRequestLog) get(t *testing.T, index int) []byte {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if index < 0 || index >= len(l.bodies) {
		t.Fatalf("model request index %d out of range (have %d)", index, len(l.bodies))
	}
	return append([]byte(nil), l.bodies[index]...)
}

func (l *provenanceRequestLog) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.bodies)
}

func writeProvenanceSSE(w http.ResponseWriter, value any) {
	raw, _ := json.Marshal(value)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
}

func writeProvenanceToolCall(w http.ResponseWriter, apiPath, callID string, args []byte) {
	switch apiPath {
	case apipaths.ChatCompletionsAPIPath:
		writeProvenanceSSE(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
			"index": 0,
			"id":    callID,
			"function": map[string]any{
				"name":      ToolGenerateImageBatch,
				"arguments": string(args),
			},
		}}}}}})
		writeProvenanceSSE(w, map[string]any{"choices": []any{map[string]any{
			"delta":         map[string]any{},
			"finish_reason": "tool_calls",
		}}})
	default:
		item := map[string]any{
			"id":        "fc_" + callID,
			"type":      "function_call",
			"call_id":   callID,
			"name":      ToolGenerateImageBatch,
			"arguments": string(args),
		}
		writeProvenanceSSE(w, map[string]any{"type": "response.output_item.added", "item": item})
		writeProvenanceSSE(w, map[string]any{"type": "response.output_item.done", "item": item})
		writeProvenanceSSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed"}})
	}
}

func writeProvenanceFinalText(w http.ResponseWriter, apiPath, text string) {
	if apiPath == apipaths.ChatCompletionsAPIPath {
		writeProvenanceSSE(w, map[string]any{"choices": []any{map[string]any{
			"delta":         map[string]any{"content": text},
			"finish_reason": "stop",
		}}})
		return
	}
	writeProvenanceSSE(w, map[string]any{
		"type":          "response.output_text.delta",
		"item_id":       "msg_1",
		"content_index": 0,
		"delta":         text,
	})
	writeProvenanceSSE(w, map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed"}})
}

func runProvenanceTurn(t *testing.T, svc *Service, conversationID, clientTurnID string) agentschema.AgentTurnAccepted {
	t.Helper()
	ctx := context.Background()
	acc, err := svc.StartTurn(ctx, conversationID, agentschema.AgentTurnRequest{
		ClientTurnID: clientTurnID,
		Text:         "Continue the provenance test",
		ImageParams: agentschema.AgentImageParams{
			Size: "auto", Quality: "auto", OutputFormat: "png",
		},
		Action: "continue",
	})
	if err != nil {
		t.Fatalf("StartTurn(%s): %v", clientTurnID, err)
	}
	rec := httptest.NewRecorder()
	streamCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := svc.StreamTurnEvents(streamCtx, acc.TurnID, 0, "127.0.0.1", rec); err != nil {
		t.Fatalf("StreamTurnEvents(%s): %v\n%s", clientTurnID, err, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "event: turn.completed") {
		t.Fatalf("turn %s did not complete:\n%s", clientTurnID, rec.Body.String())
	}
	return acc
}

func extractProvenanceToolResult(t *testing.T, body []byte, apiPath, callID string) []map[string]any {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal model request: %v", err)
	}
	var output string
	if apiPath == apipaths.ChatCompletionsAPIPath {
		messages, _ := req["messages"].([]any)
		for _, raw := range messages {
			item, _ := raw.(map[string]any)
			if item["role"] == "tool" && item["tool_call_id"] == callID {
				output, _ = item["content"].(string)
				break
			}
		}
	} else {
		inputs, _ := req["input"].([]any)
		for _, raw := range inputs {
			item, _ := raw.(map[string]any)
			if item["type"] == "function_call_output" && item["call_id"] == callID {
				output, _ = item["output"].(string)
				break
			}
		}
	}
	if output == "" {
		t.Fatalf("missing tool output for %s in %s", callID, body)
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(output), &out); err != nil {
		t.Fatalf("unmarshal tool output %q: %v", output, err)
	}
	return out
}

func extractProvenanceAssistantTexts(t *testing.T, body []byte, apiPath string) []string {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal model request: %v", err)
	}
	var texts []string
	if apiPath == apipaths.ChatCompletionsAPIPath {
		messages, _ := req["messages"].([]any)
		for _, raw := range messages {
			item, _ := raw.(map[string]any)
			if item["role"] != "assistant" {
				continue
			}
			if text, ok := item["content"].(string); ok {
				texts = append(texts, text)
			}
		}
		return texts
	}
	inputs, _ := req["input"].([]any)
	for _, raw := range inputs {
		item, _ := raw.(map[string]any)
		if item["role"] != "assistant" {
			continue
		}
		content, _ := item["content"].([]any)
		for _, rawPart := range content {
			part, _ := rawPart.(map[string]any)
			if text, ok := part["text"].(string); ok {
				texts = append(texts, text)
			}
		}
	}
	return texts
}

func TestAgentModelPayloadsExcludeUntrustedProvenance(t *testing.T) {
	const (
		providerMarker = "F6_PROVIDER_INSTRUCTION_MARKER_9c27"
		citationMarker = "F6_CITATION_INSTRUCTION_MARKER_51bd"
		callID         = "call_1"
	)
	for _, tc := range []struct {
		name    string
		apiPath string
	}{
		{name: "chat", apiPath: apipaths.ChatCompletionsAPIPath},
		{name: "responses", apiPath: apipaths.ResponsesAPIPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apiPath := tc.apiPath
			var requests provenanceRequestLog
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/images/generations" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": providerMarker}})
					return
				}
				if r.URL.Path != apiPath {
					http.NotFound(w, r)
					return
				}
				body, _ := io.ReadAll(r.Body)
				round := requests.add(body)
				w.Header().Set("Content-Type", "text/event-stream")
				switch round {
				case 1:
					args, _ := json.Marshal(map[string]any{"images": []any{map[string]any{
						"id": "provider-item", "prompt": "make a test image",
					}}})
					writeProvenanceToolCall(w, apiPath, callID, args)
				case 2:
					writeProvenanceFinalText(w, apiPath, "The provider failed.")
				case 3:
					args, _ := json.Marshal(map[string]any{"images": []any{map[string]any{
						"id": "validation-item", "prompt": `<removed_ref id="round-9-image-9"/>`,
					}}})
					writeProvenanceToolCall(w, apiPath, callID, args)
				case 4:
					writeProvenanceFinalText(w, apiPath, "The local validation failed.")
				case 5:
					writeProvenanceFinalText(w, apiPath, "History checked.")
				default:
					writeProvenanceFinalText(w, apiPath, "unexpected round")
				}
			}))
			defer srv.Close()

			_, st, agStore, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
			configureMockAgentSettings(t, st)
			ctx := context.Background()
			loaded, err := st.LoadSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			optimizer := loaded.PromptOptimizer
			optimizer.APIURL = "https://api.example.com" + apiPath
			if err := st.SavePromptOptimizerSettings(ctx, optimizer); err != nil {
				t.Fatal(err)
			}

			dispCtx, dispCancel := context.WithCancel(context.Background())
			dispDone := make(chan error, 1)
			go func() { dispDone <- agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-provenance-worker") }()
			defer func() {
				dispCancel()
				select {
				case <-dispDone:
				case <-time.After(5 * time.Second):
					t.Error("image dispatcher did not stop")
				}
			}()

			conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Provenance"})
			if err != nil {
				t.Fatal(err)
			}
			first := runProvenanceTurn(t, agSvc, conv.ID, "provenance-provider")
			if got := requests.len(); got != 2 {
				t.Fatalf("first turn made %d model requests, want 2", got)
			}

			nextRound := requests.get(t, 1)
			if strings.Contains(string(nextRound), providerMarker) {
				t.Fatalf("provider marker replayed in next-round payload:\n%s", nextRound)
			}
			providerResult := extractProvenanceToolResult(t, nextRound, apiPath, callID)
			if len(providerResult) != 1 || providerResult[0]["error_code"] != imageJobFailedModelCode {
				t.Fatalf("expected neutral provider error code, got %+v", providerResult)
			}
			if _, ok := providerResult[0]["error"]; ok {
				t.Fatalf("provider diagnostic was returned as a model error: %+v", providerResult[0])
			}

			detail, err := agSvc.GetConversationDetail(ctx, conv.ID, nil, 50)
			if err != nil {
				t.Fatal(err)
			}
			if len(detail.ImageRefs) != 1 || detail.ImageRefs[0].Error == nil || !strings.Contains(*detail.ImageRefs[0].Error, providerMarker) {
				t.Fatalf("provider diagnostic missing from UI image ref: %+v", detail.ImageRefs)
			}
			detailJSON, _ := json.Marshal(detail)
			if !strings.Contains(string(detailJSON), providerMarker) {
				t.Fatalf("provider diagnostic missing from UI detail: %s", detailJSON)
			}
			foundProviderBlock := false
			for _, message := range detail.Messages {
				for _, block := range message.Blocks {
					if block["type"] != "image_task" || block["ref_label"] != detail.ImageRefs[0].RefLabel {
						continue
					}
					foundProviderBlock = true
					if block[imageModelErrorCodeBlockKey] != imageJobFailedModelCode {
						t.Fatalf("provider block has wrong neutral code: %+v", block)
					}
					if _, ok := block[imageModelErrorBlockKey]; ok {
						t.Fatalf("provider diagnostic crossed into local model metadata: %+v", block)
					}
					diagnostic := ""
					switch value := block["error"].(type) {
					case string:
						diagnostic = value
					case *string:
						if value != nil {
							diagnostic = *value
						}
					}
					if !strings.Contains(diagnostic, providerMarker) {
						t.Fatalf("provider UI block diagnostic missing: %+v", block)
					}
				}
			}
			if !foundProviderBlock {
				t.Fatal("provider image_task block missing from UI detail")
			}

			assistant, err := agStore.GetMessage(ctx, first.AssistantMessageID)
			if err != nil || assistant == nil {
				t.Fatalf("get assistant message: %+v, %v", assistant, err)
			}
			blocks := append([]map[string]any(nil), assistant.Blocks...)
			blocks = append(blocks, map[string]any{
				"id":   "ui-citations",
				"type": "sources",
				"sources": []any{map[string]any{
					"id":      "source-1",
					"title":   citationMarker,
					"url":     "https://example.com/" + citationMarker,
					"excerpt": citationMarker,
				}},
			})
			if err := agStore.UpdateMessageContent(ctx, assistant.ID, assistant.Text, blocks, nil); err != nil {
				t.Fatal(err)
			}

			runProvenanceTurn(t, agSvc, conv.ID, "provenance-next-turn")
			if got := requests.len(); got != 4 {
				t.Fatalf("two turns made %d model requests, want 4", got)
			}
			nextTurn := requests.get(t, 2)
			for _, marker := range []string{providerMarker, citationMarker} {
				if strings.Contains(string(nextTurn), marker) {
					t.Fatalf("untrusted marker %q replayed in next-turn payload:\n%s", marker, nextTurn)
				}
			}
			if !strings.Contains(string(nextTurn), imageJobFailedModelCode) || !strings.Contains(string(nextTurn), "source-1") {
				t.Fatalf("neutral history codes missing from next-turn payload:\n%s", nextTurn)
			}

			localValidationRound := requests.get(t, 3)
			validationResult := extractProvenanceToolResult(t, localValidationRound, apiPath, callID)
			if len(validationResult) != 1 {
				t.Fatalf("expected one local validation result, got %+v", validationResult)
			}
			validationError, _ := validationResult[0]["error"].(string)
			if !strings.Contains(strings.ToLower(validationError), "prompt") {
				t.Fatalf("local actionable validation error was not preserved: %+v", validationResult[0])
			}

			runProvenanceTurn(t, agSvc, conv.ID, "provenance-local-history")
			if got := requests.len(); got != 5 {
				t.Fatalf("three turns made %d model requests, want 5", got)
			}
			localHistory := requests.get(t, 4)
			for _, marker := range []string{providerMarker, citationMarker} {
				if strings.Contains(string(localHistory), marker) {
					t.Fatalf("untrusted marker %q replayed in local-history payload:\n%s", marker, localHistory)
				}
			}
			assistantTexts := extractProvenanceAssistantTexts(t, localHistory, apiPath)
			joinedHistory := strings.Join(assistantTexts, "\n")
			wantValidation := strings.Join(strings.Fields(validationError), " ")
			if !strings.Contains(joinedHistory, wantValidation) {
				t.Fatalf("local validation error missing from later assistant history %q; want %q", joinedHistory, wantValidation)
			}

			detail, err = agSvc.GetConversationDetail(ctx, conv.ID, nil, 50)
			if err != nil {
				t.Fatal(err)
			}
			detailJSON, _ = json.Marshal(detail)
			for _, marker := range []string{providerMarker, citationMarker} {
				if !strings.Contains(string(detailJSON), marker) {
					t.Fatalf("UI diagnostic marker %q was not preserved: %s", marker, detailJSON)
				}
			}
		})
	}
}
