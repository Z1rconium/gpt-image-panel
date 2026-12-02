package agentclient

import "testing"

func TestChatAndResponsesStreamParsers(t *testing.T) {
	cp := NewChatStreamParser("sk-secret")
	var chatEvents []AgentStreamEvent
	for _, frame := range []map[string]any{
		{"choices": []any{map[string]any{"delta": map[string]any{"content": "Hello "}}}},
		{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{
			map[string]any{"index": 0, "id": "call_1", "function": map[string]any{"name": "generate_image_batch", "arguments": `{"images":[`}},
		}}}}},
		{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{
			map[string]any{"index": 0, "function": map[string]any{"arguments": `{"id":"a","prompt":"cat"}]}`}},
		}}, "finish_reason": "tool_calls"}}},
	} {
		evs, err := cp.Feed(frame)
		if err != nil {
			t.Fatalf("chat Feed error: %v", err)
		}
		chatEvents = append(chatEvents, evs...)
	}
	chatEvents = append(chatEvents, cp.Finish()...)
	if len(chatEvents) != 4 {
		t.Fatalf("expected 4 chat events (TextDelta, ToolCallStarted, ToolCallComplete, Finish), got %d: %+v", len(chatEvents), chatEvents)
	}

	// Responses parser: search + text delta + annotation + non-duplicated output_item.done + completed
	rp := NewResponsesStreamParser("sk-secret")
	var respEvents []AgentStreamEvent
	for _, frame := range []map[string]any{
		{"type": "response.web_search_call.searching", "item_id": "ws_1"},
		{"type": "response.output_text.delta", "item_id": "msg_1", "content_index": 0, "delta": "See 🌲 here."},
		{"type": "response.output_text.annotation.added", "item_id": "msg_1", "content_index": 0, "annotation": map[string]any{
			"type": "url_citation", "url": "https://example.com/tree", "title": "Tree", "start_index": 4, "end_index": 5,
		}},
		{"type": "response.output_item.done", "item": map[string]any{
			"id": "msg_1", "type": "message",
			"content": []any{map[string]any{"type": "output_text", "text": "See 🌲 here.", "annotations": []any{}}},
		}},
		{"type": "response.completed", "response": map[string]any{"status": "completed"}},
	} {
		evs, err := rp.Feed(frame)
		if err != nil {
			t.Fatalf("responses Feed error: %v", err)
		}
		respEvents = append(respEvents, evs...)
	}
	respEvents = append(respEvents, rp.Finish()...)
	// Should NOT duplicate TextDelta from output_item.done because _text_seen tracked (msg_1, 0)
	textCount := 0
	citeCount := 0
	for _, ev := range respEvents {
		switch ev.(type) {
		case TextDelta:
			textCount++
		case SourceCitation:
			citeCount++
		}
	}
	if textCount != 1 || citeCount != 1 {
		t.Fatalf("expected textCount=1 citeCount=1, got %d %d (%+v)", textCount, citeCount, respEvents)
	}
}

func TestSafeSourceURLRejectsUnsafeSchemesAndControlChars(t *testing.T) {
	if SafeSourceURL("https://example.com/a?x=1") == "" {
		t.Fatal("expected valid https URL")
	}
	for _, bad := range []string{"javascript:alert(1)", "http://user:pass@example.com", "https://example.com/\nline"} {
		if SafeSourceURL(bad) != "" {
			t.Fatalf("expected empty for unsafe URL %q", bad)
		}
	}
}
