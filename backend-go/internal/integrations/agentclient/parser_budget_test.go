package agentclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type parserBudgetCall struct {
	id   string
	args string
}

type parserBudgetHarness struct {
	kind      string
	chat      *ChatStreamParser
	responses *ResponsesStreamParser
}

func newParserBudgetHarness(kind string) *parserBudgetHarness {
	h := &parserBudgetHarness{kind: kind}
	switch kind {
	case "chat_stream":
		h.chat = NewChatStreamParser()
	case "chat_complete":
	case "responses_stream":
		h.responses = NewResponsesStreamParser()
	case "responses_complete":
	default:
		panic("unknown parser budget harness kind: " + kind)
	}
	return h
}

func parserBudgetCalls(count int, args string) []parserBudgetCall {
	calls := make([]parserBudgetCall, count)
	for i := range calls {
		calls[i] = parserBudgetCall{id: fmt.Sprintf("call_%d", i), args: args}
	}
	return calls
}

func parserBudgetSizedCalls(sizes []int) []parserBudgetCall {
	calls := make([]parserBudgetCall, len(sizes))
	for i, size := range sizes {
		calls[i] = parserBudgetCall{id: fmt.Sprintf("call_%d", i), args: sizedParserBudgetJSONObject(size)}
	}
	return calls
}

func sizedParserBudgetJSONObject(size int) string {
	const prefix = `{"reason":"`
	const suffix = `"}`
	if size < len(prefix)+len(suffix) {
		panic("invalid test JSON size")
	}
	return prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
}

func parserBudgetChatRawCalls(calls []parserBudgetCall) []any {
	raw := make([]any, len(calls))
	for i, call := range calls {
		raw[i] = map[string]any{
			"index": i,
			"id":    call.id,
			"function": map[string]any{
				"name":      "continue_generation",
				"arguments": call.args,
			},
		}
	}
	return raw
}

func parserBudgetResponseItem(call parserBudgetCall) map[string]any {
	return map[string]any{
		"id":        "item_" + call.id,
		"type":      "function_call",
		"call_id":   call.id,
		"name":      "continue_generation",
		"arguments": call.args,
	}
}

func parserBudgetResponseItems(calls []parserBudgetCall) []any {
	raw := make([]any, len(calls))
	for i, call := range calls {
		raw[i] = parserBudgetResponseItem(call)
	}
	return raw
}

func (h *parserBudgetHarness) parse(calls []parserBudgetCall) ([]AgentStreamEvent, error) {
	switch h.kind {
	case "chat_stream":
		events, err := h.chat.Feed(map[string]any{"choices": []any{map[string]any{
			"delta":         map[string]any{"tool_calls": parserBudgetChatRawCalls(calls)},
			"finish_reason": "tool_calls",
		}}})
		if err != nil {
			return events, err
		}
		return append(events, h.chat.Finish()...), nil
	case "chat_complete":
		return ParseCompleteChatResponse(map[string]any{"choices": []any{map[string]any{
			"message":       map[string]any{"tool_calls": parserBudgetChatRawCalls(calls)},
			"finish_reason": "tool_calls",
		}}})
	case "responses_stream":
		events, err := h.responses.Feed(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"status": "completed",
				"output": parserBudgetResponseItems(calls),
			},
		})
		if err != nil {
			return events, err
		}
		return append(events, h.responses.Finish()...), nil
	case "responses_complete":
		return ParseCompleteResponsesResponse(map[string]any{
			"status": "completed",
			"output": parserBudgetResponseItems(calls),
		})
	default:
		panic("unknown parser budget harness kind: " + h.kind)
	}
}

func (h *parserBudgetHarness) startEmptyStreamCalls(count int) error {
	calls := parserBudgetCalls(count, "")
	switch h.kind {
	case "chat_stream":
		_, err := h.chat.Feed(map[string]any{"choices": []any{map[string]any{
			"delta": map[string]any{"tool_calls": parserBudgetChatRawCalls(calls)},
		}}})
		return err
	case "responses_stream":
		for _, call := range calls {
			if _, err := h.responses.Feed(map[string]any{
				"type": "response.output_item.added",
				"item": parserBudgetResponseItem(call),
			}); err != nil {
				return err
			}
		}
		return nil
	default:
		panic("startEmptyStreamCalls requires a streaming parser")
	}
}

func (h *parserBudgetHarness) feedDelta(callIndex int, delta string) ([]AgentStreamEvent, error) {
	switch h.kind {
	case "chat_stream":
		return h.chat.Feed(map[string]any{"choices": []any{map[string]any{
			"delta": map[string]any{"tool_calls": []any{map[string]any{
				"index": callIndex,
				"function": map[string]any{
					"arguments": delta,
				},
			}}},
		}}})
	case "responses_stream":
		return h.responses.Feed(map[string]any{
			"type":    "response.function_call_arguments.delta",
			"item_id": fmt.Sprintf("item_call_%d", callIndex),
			"delta":   delta,
		})
	default:
		panic("feedDelta requires a streaming parser")
	}
}

func (h *parserBudgetHarness) finishDeltas() ([]AgentStreamEvent, error) {
	switch h.kind {
	case "chat_stream":
		events, err := h.chat.Feed(map[string]any{"choices": []any{map[string]any{
			"delta":         map[string]any{},
			"finish_reason": "tool_calls",
		}}})
		if err != nil {
			return events, err
		}
		return append(events, h.chat.Finish()...), nil
	case "responses_stream":
		events, err := h.responses.Feed(map[string]any{
			"type":     "response.completed",
			"response": map[string]any{"status": "completed"},
		})
		if err != nil {
			return events, err
		}
		return append(events, h.responses.Finish()...), nil
	default:
		panic("finishDeltas requires a streaming parser")
	}
}

func (h *parserBudgetHarness) retainedCalls() int {
	switch h.kind {
	case "chat_stream":
		return len(h.chat.calls)
	case "responses_stream":
		return len(h.responses.calls)
	default:
		return 0
	}
}

func (h *parserBudgetHarness) retainedArgumentBytes() int {
	switch h.kind {
	case "chat_stream":
		return h.chat.argBudget.totalBytes
	case "responses_stream":
		return h.responses.argBudget.totalBytes
	default:
		return 0
	}
}

func (h *parserBudgetHarness) retainedCallArgumentBytes(callIndex int) int {
	switch h.kind {
	case "chat_stream":
		if call := h.chat.calls[callIndex]; call != nil {
			return len(call.args)
		}
	case "responses_stream":
		if call := h.responses.calls[fmt.Sprintf("item_call_%d", callIndex)]; call != nil {
			return len(call.args)
		}
	default:
		panic("retainedCallArgumentBytes requires a streaming parser")
	}
	return -1
}

func parserBudgetCompletedCalls(events []AgentStreamEvent) []ToolCallComplete {
	var calls []ToolCallComplete
	for _, event := range events {
		if call, ok := event.(ToolCallComplete); ok {
			calls = append(calls, call)
		}
	}
	return calls
}

func requireParserBudgetError(t *testing.T, events []AgentStreamEvent, err error, messagePart string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected budget error containing %q, got events %+v", messagePart, events)
	}
	if len(events) != 0 {
		t.Fatalf("budget error returned partial events: %+v", events)
	}
	var clientErr *ClientError
	if !errors.As(err, &clientErr) {
		t.Fatalf("expected ClientError, got %T: %v", err, err)
	}
	if clientErr.Status != 502 {
		t.Fatalf("expected status 502, got %d", clientErr.Status)
	}
	if !strings.Contains(clientErr.Message, messagePart) {
		t.Fatalf("expected error containing %q, got %q", messagePart, clientErr.Message)
	}
}

func requireParserBudgetValidFinish(t *testing.T, events []AgentStreamEvent) {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("expected a terminal Finish event")
	}
	finish, ok := events[len(events)-1].(Finish)
	if !ok || !finish.Complete || finish.Truncated {
		t.Fatalf("expected complete, untruncated Finish, got %+v", events[len(events)-1])
	}
}

func parserBudgetTotalSizes(over bool) []int {
	base := MaxToolArgumentsBytesPerRound / 5
	sizes := []int{base, base, base, base, MaxToolArgumentsBytesPerRound - 4*base}
	if over {
		sizes[len(sizes)-1]++
	}
	return sizes
}

func TestParserToolCallCountBudget(t *testing.T) {
	kinds := []string{"chat_stream", "chat_complete", "responses_stream", "responses_complete"}
	for _, kind := range kinds {
		for _, tc := range []struct {
			name    string
			count   int
			wantErr bool
		}{
			{name: "eight_allowed", count: MaxToolCallsPerRound},
			{name: "nine_rejected", count: MaxToolCallsPerRound + 1, wantErr: true},
			{name: "huge_array_rejected_at_nine", count: 4096, wantErr: true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				h := newParserBudgetHarness(kind)
				events, err := h.parse(parserBudgetCalls(tc.count, `{"reason":"ok"}`))
				if tc.wantErr {
					requireParserBudgetError(t, events, err, "too many tool calls")
					if strings.HasSuffix(kind, "_stream") && h.retainedCalls() != MaxToolCallsPerRound {
						t.Fatalf("retained %d calls after rejection, want %d", h.retainedCalls(), MaxToolCallsPerRound)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := len(parserBudgetCompletedCalls(events)); got != MaxToolCallsPerRound {
					t.Fatalf("got %d complete calls, want %d", got, MaxToolCallsPerRound)
				}
				requireParserBudgetValidFinish(t, events)
			})
		}
	}
}

func TestParserPerCallArgumentByteBudget(t *testing.T) {
	for _, kind := range []string{"chat_stream", "chat_complete", "responses_stream", "responses_complete"} {
		for _, tc := range []struct {
			name    string
			size    int
			wantErr bool
		}{
			{name: "exact_allowed", size: MaxToolCallArgumentsBytes},
			{name: "one_byte_over_rejected", size: MaxToolCallArgumentsBytes + 1, wantErr: true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				h := newParserBudgetHarness(kind)
				events, err := h.parse(parserBudgetSizedCalls([]int{tc.size}))
				if tc.wantErr {
					requireParserBudgetError(t, events, err, "per-call limit")
					if h.retainedCalls() != 0 || h.retainedArgumentBytes() != 0 {
						t.Fatalf("oversize call was retained: calls=%d bytes=%d", h.retainedCalls(), h.retainedArgumentBytes())
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				calls := parserBudgetCompletedCalls(events)
				if len(calls) != 1 || len(calls[0].ArgumentsJSON) != tc.size {
					t.Fatalf("exact-limit call was not preserved: %+v", calls)
				}
				requireParserBudgetValidFinish(t, events)
			})
		}
	}
}

func TestParserHugeArgumentArrayRejectedBeforeEmission(t *testing.T) {
	args := `{"images":[` + strings.Repeat("null,", MaxToolCallArgumentsBytes/4) + `null]}`
	if !json.Valid([]byte(args)) {
		t.Fatal("test argument array is not valid JSON")
	}
	if len(args) <= MaxToolCallArgumentsBytes {
		t.Fatalf("test argument array has only %d bytes", len(args))
	}
	for _, kind := range []string{"chat_stream", "chat_complete", "responses_stream", "responses_complete"} {
		t.Run(kind, func(t *testing.T) {
			h := newParserBudgetHarness(kind)
			events, err := h.parse([]parserBudgetCall{{id: "call_0", args: args}})
			requireParserBudgetError(t, events, err, "per-call limit")
			if h.retainedCalls() != 0 || h.retainedArgumentBytes() != 0 {
				t.Fatalf("huge argument array was retained: calls=%d bytes=%d", h.retainedCalls(), h.retainedArgumentBytes())
			}
		})
	}
}

func TestParserTotalArgumentByteBudget(t *testing.T) {
	for _, kind := range []string{"chat_stream", "chat_complete", "responses_stream", "responses_complete"} {
		for _, over := range []bool{false, true} {
			name := "exact_allowed"
			if over {
				name = "one_byte_over_rejected"
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				sizes := parserBudgetTotalSizes(over)
				h := newParserBudgetHarness(kind)
				events, err := h.parse(parserBudgetSizedCalls(sizes))
				if over {
					requireParserBudgetError(t, events, err, "per-round total limit")
					if strings.HasSuffix(kind, "_stream") {
						if h.retainedCalls() != 4 {
							t.Fatalf("retained %d calls after aggregate rejection, want 4", h.retainedCalls())
						}
						wantBytes := sizes[0] + sizes[1] + sizes[2] + sizes[3]
						if h.retainedArgumentBytes() != wantBytes {
							t.Fatalf("retained argument bytes=%d, want %d", h.retainedArgumentBytes(), wantBytes)
						}
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				calls := parserBudgetCompletedCalls(events)
				total := 0
				for _, call := range calls {
					total += len(call.ArgumentsJSON)
				}
				if len(calls) != len(sizes) || total != MaxToolArgumentsBytesPerRound {
					t.Fatalf("exact aggregate limit not preserved: calls=%d bytes=%d", len(calls), total)
				}
				requireParserBudgetValidFinish(t, events)
			})
		}
	}
}

func TestStreamPerCallArgumentDeltaBurstBudget(t *testing.T) {
	for _, kind := range []string{"chat_stream", "responses_stream"} {
		t.Run(kind, func(t *testing.T) {
			h := newParserBudgetHarness(kind)
			if err := h.startEmptyStreamCalls(1); err != nil {
				t.Fatal(err)
			}
			args := sizedParserBudgetJSONObject(MaxToolCallArgumentsBytes)
			const chunkSize = 4096
			for offset := 0; offset < len(args); offset += chunkSize {
				end := min(offset+chunkSize, len(args))
				if events, err := h.feedDelta(0, args[offset:end]); err != nil || len(events) != 0 {
					t.Fatalf("delta at byte %d failed: events=%+v err=%v", offset, events, err)
				}
			}
			if got := h.retainedCallArgumentBytes(0); got != MaxToolCallArgumentsBytes {
				t.Fatalf("retained delta bytes=%d, want %d", got, MaxToolCallArgumentsBytes)
			}
			events, err := h.feedDelta(0, "x")
			requireParserBudgetError(t, events, err, "per-call limit")
			if got := h.retainedCallArgumentBytes(0); got != MaxToolCallArgumentsBytes {
				t.Fatalf("offending delta changed retained bytes to %d", got)
			}
			if got := h.retainedArgumentBytes(); got != MaxToolCallArgumentsBytes {
				t.Fatalf("offending delta changed aggregate bytes to %d", got)
			}
		})
	}
}

func TestStreamTotalArgumentDeltaBurstBudget(t *testing.T) {
	for _, kind := range []string{"chat_stream", "responses_stream"} {
		for _, over := range []bool{false, true} {
			name := "exact_allowed"
			if over {
				name = "one_byte_over_rejected"
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				sizes := parserBudgetTotalSizes(over)
				h := newParserBudgetHarness(kind)
				if err := h.startEmptyStreamCalls(len(sizes)); err != nil {
					t.Fatal(err)
				}
				lastDeltaBytes := 0
				for i, size := range sizes {
					args := sizedParserBudgetJSONObject(size)
					midpoint := len(args) / 2
					for deltaIndex, delta := range []string{args[:midpoint], args[midpoint:]} {
						lastDeltaBytes = len(delta)
						events, err := h.feedDelta(i, delta)
						if over && i == len(sizes)-1 && deltaIndex == 1 {
							requireParserBudgetError(t, events, err, "per-round total limit")
							wantRetained := MaxToolArgumentsBytesPerRound + 1 - lastDeltaBytes
							if h.retainedArgumentBytes() != wantRetained {
								t.Fatalf("retained aggregate bytes=%d, want %d", h.retainedArgumentBytes(), wantRetained)
							}
							return
						}
						if err != nil || len(events) != 0 {
							t.Fatalf("call %d delta failed: events=%+v err=%v", i, events, err)
						}
					}
				}
				if over {
					t.Fatal("expected final delta to exceed aggregate budget")
				}
				events, err := h.finishDeltas()
				if err != nil {
					t.Fatal(err)
				}
				calls := parserBudgetCompletedCalls(events)
				total := 0
				for _, call := range calls {
					total += len(call.ArgumentsJSON)
				}
				if len(calls) != len(sizes) || total != MaxToolArgumentsBytesPerRound {
					t.Fatalf("exact streamed aggregate limit not preserved: calls=%d bytes=%d", len(calls), total)
				}
				requireParserBudgetValidFinish(t, events)
			})
		}
	}
}

func TestResponsesStreamArgumentSnapshotReplacementBudget(t *testing.T) {
	p := NewResponsesStreamParser()
	args := sizedParserBudgetJSONObject(4096)
	item := parserBudgetResponseItem(parserBudgetCall{id: "call_0", args: args})
	frames := []map[string]any{
		{"type": "response.output_item.added", "item": item},
		{"type": "response.function_call_arguments.done", "item_id": "item_call_0", "arguments": args},
		{"type": "response.output_item.done", "item": item},
		{"type": "response.completed", "response": map[string]any{"status": "completed", "output": []any{item}}},
	}
	var events []AgentStreamEvent
	for _, frame := range frames {
		feedEvents, err := p.Feed(frame)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, feedEvents...)
	}
	events = append(events, p.Finish()...)
	calls := parserBudgetCompletedCalls(events)
	if len(calls) != 1 || calls[0].ArgumentsJSON != args {
		t.Fatalf("valid streamed call changed across snapshots: %+v", calls)
	}
	if p.argBudget.totalBytes != len(args) {
		t.Fatalf("repeated snapshots consumed cumulative budget: got %d, want %d", p.argBudget.totalBytes, len(args))
	}
	requireParserBudgetValidFinish(t, events)
}
