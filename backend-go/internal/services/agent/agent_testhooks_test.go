//go:build testhooks

package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const samplePNGB64 = "iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAADklEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="

func configureMockAgentSettings(t *testing.T, st *settingsstore.Store, upstreamURL string) {
	t.Helper()
	t.Setenv("GO_TEST_REWRITE_EXAMPLE_HOSTS", "1")
	t.Setenv("GO_TEST_UPSTREAM_ORIGIN", upstreamURL)

	ctx := context.Background()
	_ = st.SavePromptOptimizerSettings(ctx, settingsstore.PromptOptimizerSettings{
		Enabled:        true,
		APIURL:         "https://api.example.com/v1/responses",
		APIKey:         "sk-opt",
		Model:          "gpt-4o",
		TimeoutSeconds: 10,
	})
	_ = st.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{
		Enabled:            true,
		AgentEnabled:       true,
		AgentModel:         "gpt-4o",
		AgentMaxToolRounds: 3,
	})
	loaded, _ := st.LoadSettings(ctx)
	if len(loaded.Presets) > 0 {
		loaded.Presets[0].APIURL = "https://api.example.com"
		loaded.Presets[0].APIKey = "sk-img"
		loaded.Presets[0].DefaultModel = "gpt-image-1"
		_ = st.ReplaceSettings(ctx, loaded, time.Now().UTC())
	}
}

func TestAgentTurnExecutionToolBatchAndSSE(t *testing.T) {
	var round int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/images/generations" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"b64_json": samplePNGB64}},
			})
			return
		}
		round++
		w.Header().Set("Content-Type", "text/event-stream")
		if round == 1 {
			args, _ := json.Marshal(map[string]any{
				"images": []map[string]any{{"id": "hero", "prompt": "a tiny pixel hero"}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch"}}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch","arguments":%q}}`, string(args)))
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","item_id":"msg_1","content_index":0,"delta":"Created the pixel hero! <ref id=\"round-1-image-1\"/>"}`)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
	}))
	defer srv.Close()

	_, st, _, _, _, agSvc := seedAgentServiceEnv(t, 4)
	configureMockAgentSettings(t, st, srv.URL)

	// Start the imagejobs dispatcher so generate_image_batch executes end-to-end
	dispCtx, dispCancel := context.WithCancel(context.Background())
	defer dispCancel()
	go func() {
		_ = agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-img-worker")
	}()

	ctx := context.Background()
	conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Tool Run"})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "turn-e2e-1",
		Text:         "Make a tiny pixel hero",
		ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:       "continue",
	})
	if err != nil || acc.Replayed {
		t.Fatalf("StartTurn=(%+v,%v)", acc, err)
	}

	// Stream SSE until turn completes cleanly
	streamRec := httptest.NewRecorder()
	sCtx, sCancel := context.WithTimeout(ctx, 10*time.Second)
	defer sCancel()
	if err := agSvc.StreamTurnEvents(sCtx, acc.TurnID, 0, "127.0.0.1", streamRec); err != nil {
		t.Fatalf("StreamTurnEvents: %v", err)
	}
	sseBody := streamRec.Body.String()
	if !strings.Contains(sseBody, "event: turn.completed") {
		t.Fatalf("expected turn.completed SSE frame, got:\n%s", sseBody)
	}

	detail, err := agSvc.GetConversationDetail(ctx, conv.ID, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Messages) != 2 || len(detail.ImageRefs) != 1 {
		t.Fatalf("expected 2 messages and 1 generated image ref, got msgs=%d refs=%d", len(detail.Messages), len(detail.ImageRefs))
	}
	if strings.Contains(detail.Messages[1].Text, "<ref") {
		t.Fatalf("expected <ref/> stripped from visible assistant text, got %q", detail.Messages[1].Text)
	}
	_ = base64.StdEncoding
}
