package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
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

const samplePNGB64 = "iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAADklEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="

func configureMockAgentSettings(t *testing.T, st *settingsstore.Store) {
	t.Helper()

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

func makeSampleJPEGB64(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: 220, G: 110, B: 40, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func extractToolResultItems(t *testing.T, body []byte, callID string) []map[string]any {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal LLM request: %v", err)
	}
	inputs, _ := req["input"].([]any)
	for _, raw := range inputs {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "function_call_output" || item["call_id"] != callID {
			continue
		}
		outStr, _ := item["output"].(string)
		var out []map[string]any
		if err := json.Unmarshal([]byte(outStr), &out); err != nil {
			t.Fatalf("unmarshal tool output %q: %v", outStr, err)
		}
		return out
	}
	t.Fatalf("missing function_call_output for call_id=%s in %s", callID, string(body))
	return nil
}

func TestAgentTurnExecutionToolBatchAndSSE(t *testing.T) {
	var round atomic.Int32
	var genCalls atomic.Int32
	var mu sync.Mutex
	var round2Body []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/images/generations" {
			genCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"b64_json": samplePNGB64}},
			})
			return
		}
		reqBody, _ := io.ReadAll(r.Body)
		curRound := round.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if curRound == 1 {
			args, _ := json.Marshal(map[string]any{
				"images": []map[string]any{{"id": "hero", "prompt": "a tiny pixel hero"}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch"}}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch","arguments":%q}}`, string(args)))
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
			return
		}
		mu.Lock()
		round2Body = reqBody
		mu.Unlock()
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","item_id":"msg_1","content_index":0,"delta":"Created the pixel hero! <ref id=\"round-1-image-1\"/>"}`)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
	}))
	defer srv.Close()

	_, st, _, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
	configureMockAgentSettings(t, st)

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
	if genCalls.Load() != 1 {
		t.Fatalf("expected /v1/images/generations to be hit once, got %d", genCalls.Load())
	}

	mu.Lock()
	r2 := round2Body
	mu.Unlock()
	toolOut := extractToolResultItems(t, r2, "call_1")
	if len(toolOut) != 1 || toolOut[0]["id"] != "hero" || toolOut[0]["status"] != "created" {
		t.Fatalf("expected tool result status=created for hero, got %+v", toolOut)
	}

	detail, err := agSvc.GetConversationDetail(ctx, conv.ID, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Messages) != 2 || len(detail.ImageRefs) != 1 {
		t.Fatalf("expected 2 messages and 1 generated image ref, got msgs=%d refs=%d", len(detail.Messages), len(detail.ImageRefs))
	}
	ref := detail.ImageRefs[0]
	if ref.Status != "succeeded" || ref.ImageID == nil || *ref.ImageID == "" || ref.Filename == nil || *ref.Filename == "" || ref.Error != nil {
		t.Fatalf("expected succeeded ImageRef with image_id/filename and nil error, got %+v", ref)
	}
	var imgBlk map[string]any
	for _, blk := range detail.Messages[1].Blocks {
		if blk["type"] == "image_task" {
			imgBlk = blk
			break
		}
	}
	if imgBlk == nil || imgBlk["status"] != "succeeded" || imgBlk["image_id"] == nil || imgBlk["image_id"] == "" || imgBlk["filename"] == nil || imgBlk["filename"] == "" {
		t.Fatalf("expected succeeded image_task block with image_id/filename, got %+v", imgBlk)
	}
	if strings.Contains(detail.Messages[1].Text, "<ref") {
		t.Fatalf("expected <ref/> stripped from visible assistant text, got %q", detail.Messages[1].Text)
	}
}

func TestAgentTurnEditFlowAndJPEGAndEmptyPromptValidation(t *testing.T) {
	jpegB64 := makeSampleJPEGB64(t)

	t.Run("edit_flow", func(t *testing.T) {
		var round, genCalls, editCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/images/generations":
				genCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": samplePNGB64}}})
				return
			case "/v1/images/edits":
				editCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": samplePNGB64}}})
				return
			}
			cur := round.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			switch cur {
			case 1:
				args, _ := json.Marshal(map[string]any{
					"images": []map[string]any{{"id": "base", "prompt": "a tiny pixel hero"}},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch"}}`)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch","arguments":%q}}`, string(args)))
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
			case 2:
				args, _ := json.Marshal(map[string]any{
					"images": []map[string]any{{"id": "edited", "prompt": `add a red hat to <ref id="round-1-image-1"/>`}},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.added","item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"generate_image_batch"}}`)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"type":"response.output_item.done","item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"generate_image_batch","arguments":%q}}`, string(args)))
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
			default:
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","item_id":"msg_1","content_index":0,"delta":"Done editing."}`)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
			}
		}))
		defer srv.Close()

		_, st, _, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
		configureMockAgentSettings(t, st)
		dispCtx, dispCancel := context.WithCancel(context.Background())
		defer dispCancel()
		go func() { _ = agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-edit-worker") }()

		ctx := context.Background()
		conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Edit Flow"})
		if err != nil {
			t.Fatal(err)
		}
		acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
			ClientTurnID: "turn-edit-1",
			Text:         "Create then edit",
			ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
			Action:       "continue",
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		sCtx, sCancel := context.WithTimeout(ctx, 10*time.Second)
		defer sCancel()
		if err := agSvc.StreamTurnEvents(sCtx, acc.TurnID, 0, "127.0.0.1", rec); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Body.String(), "event: turn.completed") {
			t.Fatalf("expected turn.completed, got:\n%s", rec.Body.String())
		}
		if genCalls.Load() != 1 || editCalls.Load() != 1 {
			t.Fatalf("expected genCalls=1 editCalls=1, got gen=%d edit=%d", genCalls.Load(), editCalls.Load())
		}
		detail, err := agSvc.GetConversationDetail(ctx, conv.ID, nil, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(detail.ImageRefs) != 2 {
			t.Fatalf("expected 2 ImageRefs, got %d", len(detail.ImageRefs))
		}
		for i, ref := range detail.ImageRefs {
			if ref.Status != "succeeded" || ref.ImageID == nil || *ref.ImageID == "" || ref.Filename == nil || *ref.Filename == "" {
				t.Fatalf("ImageRefs[%d] not succeeded: %+v", i, ref)
			}
		}
		if detail.ImageRefs[1].Mode != "edit" {
			t.Fatalf("expected second ref mode=edit, got %q", detail.ImageRefs[1].Mode)
		}
	})

	t.Run("jpeg_output_compression_default", func(t *testing.T) {
		var round atomic.Int32
		var mu sync.Mutex
		var genBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/images/generations" {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				_ = json.Unmarshal(raw, &genBody)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"b64_json": jpegB64}}})
				return
			}
			cur := round.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if cur == 1 {
				args, _ := json.Marshal(map[string]any{
					"images": []map[string]any{{"id": "jpg_1", "prompt": "a tiny pixel sunset"}},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch"}}`)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch","arguments":%q}}`, string(args)))
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","item_id":"msg_1","content_index":0,"delta":"JPEG ready."}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		_, st, _, _, ij, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
		configureMockAgentSettings(t, st)
		dispCtx, dispCancel := context.WithCancel(context.Background())
		defer dispCancel()
		go func() { _ = agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-jpeg-worker") }()

		ctx := context.Background()
		conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "JPEG"})
		if err != nil {
			t.Fatal(err)
		}
		acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
			ClientTurnID: "turn-jpeg-1",
			Text:         "Make a jpeg",
			ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "jpeg"},
			Action:       "continue",
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		sCtx, sCancel := context.WithTimeout(ctx, 10*time.Second)
		defer sCancel()
		if err := agSvc.StreamTurnEvents(sCtx, acc.TurnID, 0, "127.0.0.1", rec); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Body.String(), "event: turn.completed") {
			t.Fatalf("expected turn.completed, got:\n%s", rec.Body.String())
		}
		mu.Lock()
		gb := genBody
		mu.Unlock()
		if gb["output_format"] != "jpeg" || gb["output_compression"] != float64(100) {
			t.Fatalf("expected upstream output_format=jpeg and output_compression=100, got %+v", gb)
		}
		detail, err := agSvc.GetConversationDetail(ctx, conv.ID, nil, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(detail.ImageRefs) != 1 || detail.ImageRefs[0].Status != "succeeded" || detail.ImageRefs[0].JobID == nil {
			t.Fatalf("expected succeeded jpeg ref with job_id, got %+v", detail.ImageRefs)
		}
		job, err := ij.GetGenerateJob(ctx, *detail.ImageRefs[0].JobID)
		if err != nil || job == nil || job.OutputCompression == nil || *job.OutputCompression != 100 {
			t.Fatalf("expected persisted generate_jobs.output_compression=100, got job=%+v err=%v", job, err)
		}
	})

	t.Run("empty_prompt_after_ref_strip", func(t *testing.T) {
		var round, genCalls atomic.Int32
		var mu sync.Mutex
		var round2Body []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/images/generations" {
				genCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			reqBody, _ := io.ReadAll(r.Body)
			cur := round.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if cur == 1 {
				args, _ := json.Marshal(map[string]any{
					"images": []map[string]any{{"id": "bad", "prompt": `<removed_ref id="round-1-image-1"/>`}},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch"}}`)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", fmt.Sprintf(`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"generate_image_batch","arguments":%q}}`, string(args)))
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
				return
			}
			mu.Lock()
			round2Body = reqBody
			mu.Unlock()
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_text.delta","item_id":"msg_1","content_index":0,"delta":"Prompt was empty."}`)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.completed","response":{"status":"completed"}}`)
		}))
		defer srv.Close()

		_, st, _, _, _, agSvc := seedAgentServiceEnvWithPool(t, 4, httpx.WithTestOrigins(srv.URL, srv.URL))
		configureMockAgentSettings(t, st)
		dispCtx, dispCancel := context.WithCancel(context.Background())
		defer dispCancel()
		go func() { _ = agSvc.imageJobs.RunImageUnitDispatcher(dispCtx, "test-invalid-worker") }()

		ctx := context.Background()
		conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Empty Prompt"})
		if err != nil {
			t.Fatal(err)
		}
		acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
			ClientTurnID: "turn-empty-1",
			Text:         "Trigger empty prompt",
			ImageParams:  agentschema.AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
			Action:       "continue",
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		sCtx, sCancel := context.WithTimeout(ctx, 10*time.Second)
		defer sCancel()
		if err := agSvc.StreamTurnEvents(sCtx, acc.TurnID, 0, "127.0.0.1", rec); err != nil {
			t.Fatal(err)
		}
		if genCalls.Load() != 0 {
			t.Fatalf("expected 0 upstream image calls when prompt is empty after ref strip, got %d", genCalls.Load())
		}
		mu.Lock()
		r2 := round2Body
		mu.Unlock()
		toolOut := extractToolResultItems(t, r2, "call_1")
		if len(toolOut) != 1 || toolOut[0]["id"] != "bad" || toolOut[0]["status"] != "failed" {
			t.Fatalf("expected failed tool result for bad, got %+v", toolOut)
		}
		errMsg, _ := toolOut[0]["error"].(string)
		if !strings.Contains(errMsg, "prompt") {
			t.Fatalf("expected validation error mentioning prompt, got %q", errMsg)
		}
		detail, err := agSvc.GetConversationDetail(ctx, conv.ID, nil, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(detail.ImageRefs) != 1 || detail.ImageRefs[0].Status != "failed" {
			t.Fatalf("expected 1 failed ImageRef, got %+v", detail.ImageRefs)
		}
	})
}
