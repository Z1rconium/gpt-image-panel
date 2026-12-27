package agentclient

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
)

func errorMessageFromEvent(ev map[string]any) string {
	switch e := ev["error"].(type) {
	case map[string]any:
		if msg, ok := e["message"].(string); ok && msg != "" {
			return msg
		}
		if code, ok := e["code"].(string); ok && code != "" {
			return code
		}
		return "Agent model returned an error"
	case string:
		if e != "" {
			return e
		}
	}
	if resp, ok := ev["response"].(map[string]any); ok {
		if st, _ := resp["status"].(string); st == "failed" {
			if det, ok := resp["error"].(map[string]any); ok {
				if msg, ok := det["message"].(string); ok && msg != "" {
					return msg
				}
			}
			return "Agent model response failed"
		}
	}
	if t, _ := ev["type"].(string); t == "error" {
		if msg, ok := ev["message"].(string); ok && msg != "" {
			return msg
		}
		return "Agent model returned an error"
	}
	return ""
}

type chatToolCallState struct {
	id      string
	name    string
	started bool
	done    bool
	// args accumulates streamed argument deltas. Appending into a byte slice
	// grows amortised O(1); `arguments += delta` re-copied the whole payload per
	// delta, which is quadratic for large tool inputs.
	args []byte
}

func (c *chatToolCallState) appendArguments(delta string) {
	c.args = append(c.args, delta...)
}

// argumentsJSON returns the accumulated tool-call arguments. The conversion
// copies once so later appends can never alias a handed-out string.
func (c *chatToolCallState) argumentsJSON() string {
	return string(c.args)
}

// ChatStreamParser turns /v1/chat/completions stream events into neutral Agent events.
type ChatStreamParser struct {
	secrets      []string
	calls        map[int]*chatToolCallState
	argBudget    toolArgumentBudget
	finishReason string
	hasFinish    bool
	usage        map[string]any
}

// NewChatStreamParser creates a ChatStreamParser redacting secretValues on error payloads.
func NewChatStreamParser(secretValues ...string) *ChatStreamParser {
	return &ChatStreamParser{
		secrets: secretValues,
		calls:   make(map[int]*chatToolCallState),
		usage:   map[string]any{},
	}
}

// Feed consumes one parsed SSE JSON object and emits neutral Agent events.
func (p *ChatStreamParser) Feed(ev map[string]any) ([]AgentStreamEvent, error) {
	if msg := errorMessageFromEvent(ev); msg != "" {
		return nil, &ClientError{Status: 502, Message: redaction.RedactSensitiveText(msg, p.secrets...)}
	}
	if u, ok := ev["usage"].(map[string]any); ok {
		p.usage = u
	}
	choices, ok := ev["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil, nil
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil, nil
	}
	var out []AgentStreamEvent
	if delta, ok := choice["delta"].(map[string]any); ok {
		if content, ok := delta["content"].(string); ok && content != "" {
			out = append(out, TextDelta{Text: content})
		}
		if rawCalls, ok := delta["tool_calls"].([]any); ok {
			for _, rc := range rawCalls {
				rcMap, ok := rc.(map[string]any)
				if !ok {
					continue
				}
				idx := 0
				if iv, ok := exactInt(rcMap["index"]); ok {
					idx = iv
				}
				call := p.calls[idx]
				if call == nil {
					if err := checkNewToolCall(len(p.calls)); err != nil {
						return nil, err
					}
				}
				fn, _ := rcMap["function"].(map[string]any)
				args := ""
				hasArgs := false
				if fn != nil {
					args, hasArgs = fn["arguments"].(string)
				}
				if hasArgs {
					currentBytes := 0
					if call != nil {
						currentBytes = len(call.args)
					}
					if err := p.argBudget.appendArguments(currentBytes, args); err != nil {
						return nil, err
					}
				}
				if call == nil {
					call = &chatToolCallState{}
					p.calls[idx] = call
				}
				if id, ok := rcMap["id"].(string); ok && id != "" {
					call.id = id
				}
				if fn != nil {
					if name, ok := fn["name"].(string); ok && name != "" {
						call.name += name
					}
					if hasArgs {
						call.appendArguments(args)
					}
				}
				if call.name != "" && !call.started {
					call.started = true
					if call.id == "" {
						call.id = fmt.Sprintf("call_%d", idx)
					}
					out = append(out, ToolCallStarted{CallID: call.id, Name: call.name})
				}
			}
		}
	}
	if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
		p.finishReason = fr
		p.hasFinish = true
		out = append(out, p.completeCalls()...)
	}
	return out, nil
}

func (p *ChatStreamParser) completeCalls() []AgentStreamEvent {
	var out []AgentStreamEvent
	for _, idx := range slices.Sorted(maps.Keys(p.calls)) {
		call := p.calls[idx]
		if call.done || call.name == "" {
			continue
		}
		call.done = true
		callID := call.id
		if callID == "" {
			callID = fmt.Sprintf("call_%d", idx)
		}
		if !call.started {
			out = append(out, ToolCallStarted{CallID: callID, Name: call.name})
		}
		args := call.argumentsJSON()
		if args == "" {
			args = "{}"
		}
		out = append(out, ToolCallComplete{CallID: callID, Name: call.name, ArgumentsJSON: args})
	}
	return out
}

// Finish flushes remaining tool calls and emits the final Finish event.
func (p *ChatStreamParser) Finish() []AgentStreamEvent {
	out := p.completeCalls()
	if !p.hasFinish {
		out = append(out, Finish{StopReason: "eof", Truncated: true, Usage: p.usage, Complete: false})
		return out
	}
	out = append(out, Finish{
		StopReason: p.finishReason,
		Truncated:  p.finishReason == "length",
		Usage:      p.usage,
		Complete:   true,
	})
	return out
}

type respToolCallState struct {
	callID  string
	name    string
	started bool
	done    bool
	args    []byte
}

func (c *respToolCallState) appendArguments(delta string) {
	c.args = append(c.args, delta...)
}

func (c *respToolCallState) setArguments(args string) {
	c.args = append(c.args[:0], args...)
}

func (c *respToolCallState) argumentsJSON() string {
	return string(c.args)
}

type textSeenKey struct {
	itemID       string
	contentIndex int
}

// ResponsesStreamParser turns /v1/responses SSE events into neutral Agent events.
type ResponsesStreamParser struct {
	secrets   []string
	calls     map[string]*respToolCallState
	callOrder []string
	argBudget toolArgumentBudget
	finish    *Finish
	citations map[string]bool
	searches  map[string]SearchStatus
	textSeen  map[textSeenKey]bool
}

// NewResponsesStreamParser creates a ResponsesStreamParser redacting secretValues on error payloads.
func NewResponsesStreamParser(secretValues ...string) *ResponsesStreamParser {
	return &ResponsesStreamParser{
		secrets:   secretValues,
		calls:     make(map[string]*respToolCallState),
		citations: make(map[string]bool),
		searches:  make(map[string]SearchStatus),
		textSeen:  make(map[textSeenKey]bool),
	}
}

func (p *ResponsesStreamParser) citationsFor(anns any, itemID string, contentIdx int) []AgentStreamEvent {
	arr, ok := anns.([]any)
	if !ok || contentIdx < 0 || contentIdx >= 100 {
		return nil
	}
	var out []AgentStreamEvent
	limit := min(len(arr), 100)
	for _, raw := range arr[:limit] {
		c := CitationEvent(raw, itemID, contentIdx)
		if c == nil {
			continue
		}
		k := c.key()
		if !p.citations[k] && len(p.citations) < 100 {
			p.citations[k] = true
			out = append(out, *c)
		}
	}
	return out
}

func searchStatusEqual(a, b SearchStatus) bool {
	return a.CallID == b.CallID &&
		a.Status == b.Status &&
		a.Action == b.Action &&
		a.URL == b.URL &&
		slices.Equal(a.Queries, b.Queries)
}

func (p *ResponsesStreamParser) itemEvents(item map[string]any) []AgentStreamEvent {
	var out []AgentStreamEvent
	itemID, _ := item["id"].(string)
	switch t, _ := item["type"].(string); t {
	case "web_search_call":
		upd := SearchEvent(item, "")
		prev, exists := p.searches[upd.CallID]
		if !exists || !searchStatusEqual(prev, upd) {
			p.searches[upd.CallID] = upd
			out = append(out, upd)
		}
	case "message":
		content, _ := item["content"].([]any)
		for idx, rawPart := range content {
			if idx >= 100 {
				break
			}
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if pt, _ := part["type"].(string); pt != "output_text" {
				continue
			}
			key := textSeenKey{itemID: itemID, contentIndex: idx}
			if !p.textSeen[key] {
				if txt, ok := part["text"].(string); ok {
					p.textSeen[key] = true
					out = append(out, TextDelta{Text: txt, ItemID: itemID, ContentIndex: idx})
				}
			}
			out = append(out, p.citationsFor(part["annotations"], itemID, idx)...)
		}
	}
	return out
}

func (p *ResponsesStreamParser) callFor(item map[string]any) (*respToolCallState, error) {
	key, _ := item["id"].(string)
	if key == "" {
		key, _ = item["call_id"].(string)
	}
	call := p.calls[key]
	if call == nil {
		if err := checkNewToolCall(len(p.calls)); err != nil {
			return nil, err
		}
		call = &respToolCallState{}
	}
	args, hasArgs := item["arguments"].(string)
	if hasArgs && args != "" {
		if err := p.argBudget.resizeArguments(len(call.args), len(args)); err != nil {
			return nil, err
		}
	}
	if p.calls[key] == nil {
		p.calls[key] = call
		p.callOrder = append(p.callOrder, key)
	}
	if cid, ok := item["call_id"].(string); ok && cid != "" {
		call.callID = cid
	}
	if name, ok := item["name"].(string); ok && name != "" {
		call.name = name
	}
	if hasArgs && args != "" {
		call.setArguments(args)
	}
	return call, nil
}

func (p *ResponsesStreamParser) appendCallArguments(call *respToolCallState, delta string) error {
	if err := p.argBudget.appendArguments(len(call.args), delta); err != nil {
		return err
	}
	call.appendArguments(delta)
	return nil
}

func (p *ResponsesStreamParser) setCallArguments(call *respToolCallState, args string) error {
	if err := p.argBudget.resizeArguments(len(call.args), len(args)); err != nil {
		return err
	}
	call.setArguments(args)
	return nil
}

func (p *ResponsesStreamParser) startCall(call *respToolCallState) []AgentStreamEvent {
	if call.started || call.name == "" {
		return nil
	}
	call.started = true
	if call.callID == "" {
		call.callID = fmt.Sprintf("call_%d", len(p.calls))
	}
	return []AgentStreamEvent{ToolCallStarted{CallID: call.callID, Name: call.name}}
}

func (p *ResponsesStreamParser) completeCall(call *respToolCallState) []AgentStreamEvent {
	if call.done || call.name == "" {
		return nil
	}
	out := p.startCall(call)
	call.done = true
	args := call.argumentsJSON()
	if args == "" {
		args = "{}"
	}
	out = append(out, ToolCallComplete{CallID: call.callID, Name: call.name, ArgumentsJSON: args})
	return out
}

// Feed consumes one parsed /v1/responses SSE JSON object and emits neutral events.
func (p *ResponsesStreamParser) Feed(ev map[string]any) ([]AgentStreamEvent, error) {
	if msg := errorMessageFromEvent(ev); msg != "" {
		return nil, &ClientError{Status: 502, Message: redaction.RedactSensitiveText(msg, p.secrets...)}
	}
	evType, _ := ev["type"].(string)
	var out []AgentStreamEvent

	switch {
	case evType == "response.output_text.delta":
		if delta, ok := ev["delta"].(string); ok && delta != "" {
			itemID, _ := ev["item_id"].(string)
			idx := 0
			if iv, ok := exactInt(ev["content_index"]); ok && iv >= 0 && iv < 100 {
				idx = iv
			}
			p.textSeen[textSeenKey{itemID: itemID, contentIndex: idx}] = true
			out = append(out, TextDelta{Text: delta, ItemID: itemID, ContentIndex: idx})
		}
	case evType == "response.output_text.annotation.added":
		itemID, _ := ev["item_id"].(string)
		idx := 0
		if iv, ok := exactInt(ev["content_index"]); ok {
			idx = iv
		}
		if ann, ok := ev["annotation"]; ok && ann != nil {
			out = append(out, p.citationsFor([]any{ann}, itemID, idx)...)
		}
	case strings.HasPrefix(evType, "response.web_search_call."):
		parts := strings.Split(evType, ".")
		status := parts[len(parts)-1]
		if status == "in_progress" || status == "searching" || status == "completed" || status == "failed" {
			itemID, _ := ev["item_id"].(string)
			if itemID == "" {
				itemID = "search"
			}
			upd := SearchStatus{CallID: clipRunes(itemID, 200), Status: status, Action: "search"}
			prev, exists := p.searches[upd.CallID]
			if !exists || !searchStatusEqual(prev, upd) {
				p.searches[upd.CallID] = upd
				out = append(out, upd)
			}
		}
	case evType == "response.output_item.added":
		if item, ok := ev["item"].(map[string]any); ok {
			switch t, _ := item["type"].(string); t {
			case "web_search_call":
				out = append(out, p.itemEvents(item)...)
			case "function_call":
				call, err := p.callFor(item)
				if err != nil {
					return nil, err
				}
				out = append(out, p.startCall(call)...)
			}
		}
	case evType == "response.function_call_arguments.delta":
		itemID, _ := ev["item_id"].(string)
		if call := p.calls[itemID]; call != nil {
			if delta, ok := ev["delta"].(string); ok {
				if err := p.appendCallArguments(call, delta); err != nil {
					return nil, err
				}
			}
		}
	case evType == "response.function_call_arguments.done":
		itemID, _ := ev["item_id"].(string)
		if call := p.calls[itemID]; call != nil {
			if args, ok := ev["arguments"].(string); ok {
				if err := p.setCallArguments(call, args); err != nil {
					return nil, err
				}
			}
		}
	case evType == "response.output_item.done":
		if item, ok := ev["item"].(map[string]any); ok {
			out = append(out, p.itemEvents(item)...)
			if t, _ := item["type"].(string); t == "function_call" {
				call, err := p.callFor(item)
				if err != nil {
					return nil, err
				}
				// callFor ingests non-empty snapshots. Preserve the existing
				// output_item.done behavior for an explicitly empty snapshot.
				if args, ok := item["arguments"].(string); ok && args == "" {
					if err := p.setCallArguments(call, args); err != nil {
						return nil, err
					}
				}
				out = append(out, p.completeCall(call)...)
			}
		}
	case evType == "response.completed" || evType == "response.incomplete":
		respObj, _ := ev["response"].(map[string]any)
		status, _ := respObj["status"].(string)
		validStatus := status == "completed" || status == "incomplete"
		matchingEvent := (evType == "response.completed" && status == "completed") ||
			(evType == "response.incomplete" && status == "incomplete")
		if respObj == nil || !validStatus || !matchingEvent {
			return nil, &ClientError{Status: 502, Message: "Agent model response ended without a valid completion status"}
		}

		if output, ok := respObj["output"].([]any); ok {
			for idx, rawItem := range output {
				if idx >= 100 {
					break
				}
				item, ok := rawItem.(map[string]any)
				if !ok {
					continue
				}
				out = append(out, p.itemEvents(item)...)
				if t, _ := item["type"].(string); t == "function_call" {
					call, err := p.callFor(item)
					if err != nil {
						return nil, err
					}
					out = append(out, p.completeCall(call)...)
				}
			}
		}
		incomplete := status == "incomplete"
		if details, ok := respObj["incomplete_details"]; ok && details != nil {
			incomplete = true
		}
		usage, _ := respObj["usage"].(map[string]any)
		if usage == nil {
			usage = map[string]any{}
		}
		reason := "stop"
		if incomplete {
			reason = "length"
		}
		p.finish = &Finish{StopReason: reason, Truncated: incomplete, Usage: usage, Complete: true}
	}
	return out, nil
}

// Finish completes pending calls and returns the terminal Finish event.
func (p *ResponsesStreamParser) Finish() []AgentStreamEvent {
	var out []AgentStreamEvent
	for _, key := range p.callOrder {
		out = append(out, p.completeCall(p.calls[key])...)
	}
	if p.finish != nil {
		out = append(out, *p.finish)
	} else {
		out = append(out, Finish{StopReason: "eof", Truncated: true, Usage: map[string]any{}, Complete: false})
	}
	return out
}

// ParseCompleteChatResponse turns a non-streamed /v1/chat/completions response JSON into neutral events.
func ParseCompleteChatResponse(data map[string]any, secretValues ...string) ([]AgentStreamEvent, error) {
	if msg := errorMessageFromEvent(data); msg != "" {
		return nil, &ClientError{Status: 502, Message: redaction.RedactSensitiveText(msg, secretValues...)}
	}
	choices, _ := data["choices"].([]any)
	var choice map[string]any
	if len(choices) > 0 {
		choice, _ = choices[0].(map[string]any)
	}
	var msgBody map[string]any
	if choice != nil {
		msgBody, _ = choice["message"].(map[string]any)
	}
	var out []AgentStreamEvent
	if msgBody != nil {
		if content, ok := msgBody["content"].(string); ok && content != "" {
			out = append(out, TextDelta{Text: content})
		}
		if rawCalls, ok := msgBody["tool_calls"].([]any); ok {
			callCount := 0
			var argBudget toolArgumentBudget
			for idx, rc := range rawCalls {
				rcMap, ok := rc.(map[string]any)
				if !ok {
					continue
				}
				if err := checkNewToolCall(callCount); err != nil {
					return nil, err
				}
				callCount++
				fn, ok := rcMap["function"].(map[string]any)
				if !ok {
					continue
				}
				name, _ := fn["name"].(string)
				if name == "" {
					continue
				}
				args, _ := fn["arguments"].(string)
				if args != "" {
					if err := argBudget.resizeArguments(0, len(args)); err != nil {
						return nil, err
					}
				}
				callID, _ := rcMap["id"].(string)
				if callID == "" {
					callID = fmt.Sprintf("call_%d", idx)
				}
				if args == "" {
					args = "{}"
				}
				out = append(out,
					ToolCallStarted{CallID: callID, Name: name},
					ToolCallComplete{CallID: callID, Name: name, ArgumentsJSON: args},
				)
			}
		}
	}
	reason := "eof"
	complete := false
	if choice != nil {
		if r, ok := choice["finish_reason"].(string); ok && r != "" {
			reason = r
			complete = true
		}
	}
	usage, _ := data["usage"].(map[string]any)
	if usage == nil {
		usage = map[string]any{}
	}
	out = append(out, Finish{StopReason: reason, Truncated: reason == "length" || !complete, Usage: usage, Complete: complete})
	return out, nil
}

// ParseCompleteResponsesResponse turns a non-streamed /v1/responses response JSON into neutral events.
func ParseCompleteResponsesResponse(data map[string]any, secretValues ...string) ([]AgentStreamEvent, error) {
	if msg := errorMessageFromEvent(data); msg != "" {
		return nil, &ClientError{Status: 502, Message: redaction.RedactSensitiveText(msg, secretValues...)}
	}
	status, _ := data["status"].(string)
	if status != "completed" && status != "incomplete" {
		return nil, &ClientError{Status: 502, Message: "Agent model response ended without a valid completion status"}
	}
	var out []AgentStreamEvent
	output, _ := data["output"].([]any)
	callCount := 0
	var argBudget toolArgumentBudget
	for i, rawItem := range output {
		if i >= 100 {
			break
		}
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		itemID, _ := item["id"].(string)
		switch t, _ := item["type"].(string); t {
		case "message":
			content, _ := item["content"].([]any)
			for idx, rawPart := range content {
				if idx >= 100 {
					break
				}
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				if pt, _ := part["type"].(string); pt == "output_text" || pt == "text" {
					if txt, ok := part["text"].(string); ok && txt != "" {
						out = append(out, TextDelta{Text: txt, ItemID: itemID, ContentIndex: idx})
					}
					if anns, ok := part["annotations"].([]any); ok {
						for j, rawAnn := range anns {
							if j >= 100 {
								break
							}
							if c := CitationEvent(rawAnn, itemID, idx); c != nil {
								out = append(out, *c)
							}
						}
					}
				}
			}
		case "web_search_call":
			out = append(out, SearchEvent(item, ""))
		case "function_call":
			if err := checkNewToolCall(callCount); err != nil {
				return nil, err
			}
			callCount++
			if name, _ := item["name"].(string); name != "" {
				args, _ := item["arguments"].(string)
				if args != "" {
					if err := argBudget.resizeArguments(0, len(args)); err != nil {
						return nil, err
					}
				}
				callID, _ := item["call_id"].(string)
				if callID == "" {
					callID = itemID
				}
				if callID == "" {
					callID = fmt.Sprintf("call_%d", len(out))
				}
				if args == "" {
					args = "{}"
				}
				out = append(out,
					ToolCallStarted{CallID: callID, Name: name},
					ToolCallComplete{CallID: callID, Name: name, ArgumentsJSON: args},
				)
			}
		}
	}
	incomplete := status == "incomplete"
	if details, ok := data["incomplete_details"]; ok && details != nil {
		incomplete = true
	}
	reason := "stop"
	if incomplete {
		reason = "length"
	}
	usage, _ := data["usage"].(map[string]any)
	if usage == nil {
		usage = map[string]any{}
	}
	out = append(out, Finish{StopReason: reason, Truncated: incomplete, Usage: usage, Complete: true})
	return out, nil
}
