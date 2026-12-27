package agentclient

import "testing"

func completeResponseGateForTest(events []AgentStreamEvent) bool {
	for _, ev := range events {
		finish, ok := ev.(Finish)
		if !ok {
			continue
		}
		reasonOK := finish.StopReason == "stop" || finish.StopReason == "tool_calls" || finish.StopReason == "function_call"
		return finish.Complete && !finish.Truncated && reasonOK
	}
	return false
}

func TestParseCompleteChatResponseRequiresFinishReason(t *testing.T) {
	toolCall := map[string]any{
		"id":   "call_1",
		"type": "function",
		"function": map[string]any{
			"name":      "generate_image_batch",
			"arguments": `{"images":[{"id":"one","prompt":"cat"}]}`,
		},
	}
	body := map[string]any{
		"choices": []any{map[string]any{
			"message": map[string]any{"tool_calls": []any{toolCall}},
		}},
	}
	events, err := ParseCompleteChatResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	if completeResponseGateForTest(events) {
		t.Fatal("missing finish_reason opened the tool execution gate")
	}

	choice := body["choices"].([]any)[0].(map[string]any)
	choice["finish_reason"] = "tool_calls"
	events, err = ParseCompleteChatResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	if !completeResponseGateForTest(events) {
		t.Fatal("explicit tool_calls terminator did not open the tool execution gate")
	}

	choice["finish_reason"] = "length"
	events, err = ParseCompleteChatResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	if completeResponseGateForTest(events) {
		t.Fatal("truncated response opened the tool execution gate")
	}
}

func TestParseCompleteResponsesResponseRequiresValidStatus(t *testing.T) {
	functionCall := map[string]any{
		"id":        "fc_1",
		"type":      "function_call",
		"call_id":   "call_1",
		"name":      "generate_image_batch",
		"arguments": `{"images":[{"id":"one","prompt":"cat"}]}`,
	}
	for _, status := range []string{"", "failed", "cancelled"} {
		t.Run("reject_"+status, func(t *testing.T) {
			body := map[string]any{"output": []any{functionCall}}
			if status != "" {
				body["status"] = status
			}
			events, err := ParseCompleteResponsesResponse(body)
			if err == nil {
				t.Fatalf("status %q was accepted with events %+v", status, events)
			}
		})
	}

	t.Run("incomplete_never_opens_gate", func(t *testing.T) {
		events, err := ParseCompleteResponsesResponse(map[string]any{
			"status": "incomplete",
			"output": []any{functionCall},
		})
		if err != nil {
			t.Fatal(err)
		}
		if completeResponseGateForTest(events) {
			t.Fatal("incomplete response opened the tool execution gate")
		}
	})

	t.Run("contradictory_incomplete_details_never_open_gate", func(t *testing.T) {
		events, err := ParseCompleteResponsesResponse(map[string]any{
			"status":             "completed",
			"incomplete_details": map[string]any{"reason": "length"},
			"output":             []any{functionCall},
		})
		if err != nil {
			t.Fatal(err)
		}
		if completeResponseGateForTest(events) {
			t.Fatal("contradictory incomplete_details opened the tool execution gate")
		}
	})

	t.Run("completed_opens_gate", func(t *testing.T) {
		events, err := ParseCompleteResponsesResponse(map[string]any{
			"status": "completed",
			"output": []any{functionCall},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !completeResponseGateForTest(events) {
			t.Fatal("completed response did not open the tool execution gate")
		}
	})
}

func TestResponsesStreamRejectsMismatchedTerminalEventAndStatus(t *testing.T) {
	for _, tc := range []struct {
		eventType string
		status    string
	}{
		{eventType: "response.completed", status: "incomplete"},
		{eventType: "response.incomplete", status: "completed"},
	} {
		p := NewResponsesStreamParser()
		_, err := p.Feed(map[string]any{
			"type":     tc.eventType,
			"response": map[string]any{"status": tc.status},
		})
		if err == nil {
			t.Fatalf("%s with status %s was accepted", tc.eventType, tc.status)
		}
	}

	p := NewResponsesStreamParser()
	events, err := p.Feed(map[string]any{
		"type":     "response.incomplete",
		"response": map[string]any{"status": "incomplete"},
	})
	if err != nil {
		t.Fatal(err)
	}
	events = append(events, p.Finish()...)
	if completeResponseGateForTest(events) {
		t.Fatal("valid incomplete stream opened the tool execution gate")
	}
}
