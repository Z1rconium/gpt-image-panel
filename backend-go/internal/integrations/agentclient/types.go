// Package agentclient implements the multi-turn, tool-calling streaming LLM transport client for Agent conversations.
package agentclient

import "fmt"

// ClientError represents an upstream or framing error from the Agent model endpoint.
type ClientError struct {
	Status  int
	Message string
	Err     error
}

func (e *ClientError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *ClientError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// TimeoutError represents an Agent model request timeout (HTTP 504).
type TimeoutError struct {
	Message string
	Err     error
}

func (e *TimeoutError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return "Agent model request timed out"
}

func (e *TimeoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ToolsUnsupportedError indicates the endpoint rejected function calling or streaming tools (HTTP 422).
type ToolsUnsupportedError struct {
	Message string
}

func (e *ToolsUnsupportedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return "This endpoint does not support tool calling"
}

// AgentItem is one neutral conversation history entry sent to the model.
type AgentItem interface{ isAgentItem() }

// UserItem carries a user prompt and optional base64 image data URLs.
type UserItem struct {
	Text   string
	Images []string
}

func (UserItem) isAgentItem() {}

// AssistantTextItem carries a prior assistant reply text.
type AssistantTextItem struct {
	Text string
}

func (AssistantTextItem) isAgentItem() {}

// ToolCallItem carries one prior tool invocation.
type ToolCallItem struct {
	CallID        string
	Name          string
	ArgumentsJSON string
}

func (ToolCallItem) isAgentItem() {}

// ToolResultItem carries one tool execution output fed back to the model.
type ToolResultItem struct {
	CallID string
	Output string
}

func (ToolResultItem) isAgentItem() {}

// ToolSpec defines an OpenAI-style function tool exposed to the model.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// AgentStreamEvent is one neutral event decoded from a streaming or non-streaming model turn.
type AgentStreamEvent interface{ isAgentStreamEvent() }

// TextDelta carries incremental visible output text.
type TextDelta struct {
	Text         string
	ItemID       string
	ContentIndex int
}

func (TextDelta) isAgentStreamEvent() {}

// ToolCallStarted announces the start of a streamed function tool call.
type ToolCallStarted struct {
	CallID string
	Name   string
}

func (ToolCallStarted) isAgentStreamEvent() {}

// ToolCallComplete delivers the complete arguments of a function tool call.
type ToolCallComplete struct {
	CallID        string
	Name          string
	ArgumentsJSON string
}

func (ToolCallComplete) isAgentStreamEvent() {}

// Finish marks end of one model response round.
type Finish struct {
	StopReason string
	Truncated  bool
	Usage      map[string]any
	Complete   bool
}

func (Finish) isAgentStreamEvent() {}

// SearchStatus represents a native web_search_call status update.
type SearchStatus struct {
	CallID  string
	Status  string
	Action  string
	Queries []string
	URL     string
}

func (SearchStatus) isAgentStreamEvent() {}

// SourceCitation represents a validated URL citation annotation tied to a text item.
type SourceCitation struct {
	ItemID       string
	ContentIndex int
	Title        string
	URL          string
	StartIndex   int
	EndIndex     int
}

func (SourceCitation) isAgentStreamEvent() {}

func (s SourceCitation) key() string {
	return fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%d\x00%d", s.ItemID, s.ContentIndex, s.Title, s.URL, s.StartIndex, s.EndIndex)
}
