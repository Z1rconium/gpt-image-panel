package agentclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/llmclient"
)

const (
	errorBodyMaxBytes      = 8 * 1024
	minTotalTimeoutSeconds = 180
	// maxTotalStreamSeconds relaxes the overall stream hard cap: with the
	// per-read idle timeout (streamIdleTimeout) bounding upstream stalls, the
	// total deadline only backstops pathological trickling streams instead of
	// killing long multi-turn agent work.
	maxTotalStreamSeconds = 900
	// streamIdleTimeout bounds how long one SSE read may stall without bytes.
	streamIdleTimeout = 90 * time.Second
)

var toolsUnsupportedHints = []string{"tool", "function", "stream"}

// RequestTotalTimeoutSeconds computes the request deadline matching backend/app/integrations/agent_client.py.
func RequestTotalTimeoutSeconds(timeoutSeconds int) int {
	return max(timeoutSeconds*3, minTotalTimeoutSeconds)
}

// RequestStreamTimeoutSeconds computes the deadline for streaming requests:
// the base total, relaxed to maxTotalStreamSeconds since stream stalls are
// bounded per-read by the idle timeout instead of by the total cap.
func RequestStreamTimeoutSeconds(timeoutSeconds int) int {
	return max(RequestTotalTimeoutSeconds(timeoutSeconds), maxTotalStreamSeconds)
}

// StreamParams configures a single model round against the Agent endpoint.
type StreamParams struct {
	APIURL          string
	APIKey          string
	APIPath         string
	Model           string
	Instructions    string
	Items           []AgentItem
	Tools           []ToolSpec
	ToolChoice      string
	TimeoutSeconds  int
	MaxOutputTokens int
	WebSearch       bool
	MaxToolCalls    int
}

// Client streams multi-turn Agent responses over /v1/chat/completions or /v1/responses.
type Client struct {
	cfgStore *config.Store
	pool     *httpx.ClientPool
	llm      *llmclient.Client
}

// NewClient constructs an agentclient.Client.
func NewClient(cfgStore *config.Store, pool *httpx.ClientPool) *Client {
	if pool == nil && cfgStore != nil {
		pool = httpx.NewClientPool(nil, httpx.WithConfigStore(cfgStore))
	}
	return &Client{
		cfgStore: cfgStore,
		pool:     pool,
		llm:      llmclient.NewClient(cfgStore, pool),
	}
}

// BuildChatPayload constructs a streaming /v1/chat/completions request body.
func BuildChatPayload(model, instructions string, items []AgentItem, tools []ToolSpec, toolChoice string, maxOutputTokens int) map[string]any {
	messages := []map[string]any{{"role": "system", "content": instructions}}
	var pending map[string]any
	flush := func() {
		if pending == nil {
			return
		}
		if tc, _ := pending["tool_calls"].([]map[string]any); len(tc) == 0 {
			delete(pending, "tool_calls")
		}
		messages = append(messages, pending)
		pending = nil
	}

	for _, item := range items {
		switch it := item.(type) {
		case UserItem:
			flush()
			var urls []string
			for _, u := range it.Images {
				if strings.TrimSpace(u) != "" {
					urls = append(urls, u)
				}
			}
			var content any = it.Text
			if len(urls) > 0 {
				parts := []map[string]any{{"type": "text", "text": it.Text}}
				for _, u := range urls {
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": u, "detail": "low"},
					})
				}
				content = parts
			}
			messages = append(messages, map[string]any{"role": "user", "content": content})
		case AssistantTextItem:
			flush()
			pending = map[string]any{"role": "assistant", "content": it.Text, "tool_calls": []map[string]any{}}
		case ToolCallItem:
			if pending == nil {
				pending = map[string]any{"role": "assistant", "content": nil, "tool_calls": []map[string]any{}}
			}
			args := it.ArgumentsJSON
			if args == "" {
				args = "{}"
			}
			tc := pending["tool_calls"].([]map[string]any)
			pending["tool_calls"] = append(tc, map[string]any{
				"id":   it.CallID,
				"type": "function",
				"function": map[string]any{
					"name":      it.Name,
					"arguments": args,
				},
			})
		case ToolResultItem:
			flush()
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": it.CallID,
				"content":      it.Output,
			})
		}
	}
	flush()

	payload := map[string]any{
		"model":      model,
		"messages":   messages,
		"max_tokens": maxOutputTokens,
		"stream":     true,
	}
	if len(tools) > 0 {
		tList := make([]map[string]any, 0, len(tools))
		for _, tool := range tools {
			tList = append(tList, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        tool.Name,
					"description": tool.Description,
					"parameters":  tool.Parameters,
				},
			})
		}
		payload["tools"] = tList
		payload["tool_choice"] = toolChoice
	}
	return payload
}

// BuildResponsesPayload constructs a streaming /v1/responses request body.
func BuildResponsesPayload(model, instructions string, items []AgentItem, tools []ToolSpec, toolChoice string, maxOutputTokens int, webSearch bool, maxToolCalls int) map[string]any {
	inputItems := make([]map[string]any, 0, len(items))
	for _, item := range items {
		switch it := item.(type) {
		case UserItem:
			content := []map[string]any{{"type": "input_text", "text": it.Text}}
			for _, u := range it.Images {
				if strings.TrimSpace(u) != "" {
					content = append(content, map[string]any{"type": "input_image", "image_url": u})
				}
			}
			inputItems = append(inputItems, map[string]any{"role": "user", "content": content})
		case AssistantTextItem:
			inputItems = append(inputItems, map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "output_text", "text": it.Text}},
			})
		case ToolCallItem:
			args := it.ArgumentsJSON
			if args == "" {
				args = "{}"
			}
			inputItems = append(inputItems, map[string]any{
				"type":      "function_call",
				"call_id":   it.CallID,
				"name":      it.Name,
				"arguments": args,
			})
		case ToolResultItem:
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": it.CallID,
				"output":  it.Output,
			})
		}
	}

	payload := map[string]any{
		"model":             model,
		"instructions":      instructions,
		"input":             inputItems,
		"max_output_tokens": maxOutputTokens,
		"stream":            true,
	}
	var toolPayloads []map[string]any
	for _, tool := range tools {
		toolPayloads = append(toolPayloads, map[string]any{
			"type":        "function",
			"name":        tool.Name,
			"description": tool.Description,
			"parameters":  tool.Parameters,
		})
	}
	if webSearch {
		toolPayloads = append(toolPayloads, map[string]any{"type": "web_search"})
		payload["max_tool_calls"] = max(1, min(64, maxToolCalls))
	}
	if len(toolPayloads) > 0 {
		payload["tools"] = toolPayloads
		payload["tool_choice"] = toolChoice
	}
	return payload
}

func looksLikeToolsUnsupported(status int, bodyText string) bool {
	switch status {
	case 400, 404, 405, 415, 422:
	default:
		return false
	}
	lowered := strings.ToLower(bodyText)
	for _, hint := range toolsUnsupportedHints {
		if strings.Contains(lowered, hint) {
			return true
		}
	}
	return false
}

// StreamAgentResponse executes one model round and invokes emit for each neutral AgentStreamEvent.
func (c *Client) StreamAgentResponse(ctx context.Context, params StreamParams, emit func(AgentStreamEvent) error) error {
	cfg := (*config.Config)(nil)
	if c.cfgStore != nil {
		cfg = c.cfgStore.Load()
	}
	normPath := assistantclient.NormalizeAPIPath(params.APIPath)
	targetURL, err := assistantclient.ValidateEndpointWithPool(ctx, c.pool, params.APIURL, normPath)
	if err != nil {
		return &ClientError{Status: http.StatusBadRequest, Message: err.Error(), Err: err}
	}

	useResponses := normPath == apipaths.ResponsesAPIPath
	if params.WebSearch && !useResponses {
		return &ToolsUnsupportedError{Message: "Web search requires a Responses endpoint"}
	}

	timeoutSec := params.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 60
		if cfg != nil && cfg.PromptOptimizerTimeoutSeconds > 0 {
			timeoutSec = cfg.PromptOptimizerTimeoutSeconds
		}
	}
	model := strings.TrimSpace(params.Model)
	if model == "" && cfg != nil {
		model = strings.TrimSpace(cfg.PromptOptimizerModel)
	}
	if model == "" {
		model = "gpt-4o-mini"
	}
	toolChoice := params.ToolChoice
	if toolChoice == "" {
		toolChoice = "auto"
	}
	maxOut := params.MaxOutputTokens
	if maxOut <= 0 {
		maxOut = 4096
	}

	var payload map[string]any
	if useResponses {
		payload = BuildResponsesPayload(model, params.Instructions, params.Items, params.Tools, toolChoice, maxOut, params.WebSearch, params.MaxToolCalls)
	} else {
		payload = BuildChatPayload(model, params.Instructions, params.Items, params.Tools, toolChoice, maxOut)
	}
	bodyBytes, err := utils.MarshalNoEscapeHTML(payload)
	if err != nil {
		return err
	}

	if c.llm == nil {
		return errors.New("agent HTTP client pool is not configured")
	}

	maxRespBytes := int64(4 * 1024 * 1024)
	if cfg != nil && cfg.AIAssistantMaxResponseMB > 0 {
		maxRespBytes = int64(cfg.AIAssistantMaxResponseMB) * 1024 * 1024
	}
	maxFrameBytes := int64(4 * 1024 * 1024)
	if cfg != nil && cfg.StreamingMaxFrameMB > 0 {
		maxFrameBytes = min(int64(cfg.StreamingMaxFrameMB)*1024*1024, maxRespBytes)
	} else {
		maxFrameBytes = min(maxFrameBytes, maxRespBytes)
	}

	resp, reqCtx, cancel, err := c.llm.PostStream(ctx, llmclient.StreamRequestParams{
		TargetURL:         targetURL,
		APIKey:            params.APIKey,
		Body:              bodyBytes,
		TimeoutKind:       httpx.TimeoutUpstream,
		TimeoutSeconds:    RequestStreamTimeoutSeconds(timeoutSec),
		ErrorBodyMaxBytes: errorBodyMaxBytes,
		Label:             "Agent endpoint",
	})
	if err != nil {
		var toErr *llmclient.TimeoutError
		if errors.As(err, &toErr) {
			return &TimeoutError{Err: toErr.Err}
		}
		var llmErr *llmclient.Error
		if errors.As(err, &llmErr) {
			if len(params.Tools) > 0 && len(llmErr.RawBody) > 0 && looksLikeToolsUnsupported(llmErr.Status, string(llmErr.RawBody)) {
				return &ToolsUnsupportedError{}
			}
			return &ClientError{Status: llmErr.Status, Message: llmErr.Message, Err: llmErr.Err}
		}
		return err
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return c.consumeSSEStream(reqCtx, cancel, resp.Body, maxRespBytes, maxFrameBytes, useResponses, params.APIKey, emit)
	}

	// Non-streaming JSON body fallback when gateway ignored stream=true
	decoded, err := llmclient.ReadBoundedJSON(reqCtx, resp.Body, maxRespBytes, "Agent", params.APIKey)
	if err != nil {
		if ctx.Err() != nil && reqCtx.Err() != context.DeadlineExceeded {
			return ctx.Err()
		}
		var toErr *llmclient.TimeoutError
		if errors.As(err, &toErr) {
			return &TimeoutError{Err: toErr.Err}
		}
		var llmErr *llmclient.Error
		if errors.As(err, &llmErr) {
			return &ClientError{Status: llmErr.Status, Message: llmErr.Message, Err: llmErr.Err}
		}
		return err
	}
	var events []AgentStreamEvent
	if useResponses {
		events, err = ParseCompleteResponsesResponse(decoded, params.APIKey)
	} else {
		events, err = ParseCompleteChatResponse(decoded, params.APIKey)
	}
	if err != nil {
		return err
	}
	for _, ev := range events {
		if err := emit(ev); err != nil {
			return err
		}
	}
	return nil
}

type streamParser interface {
	Feed(map[string]any) ([]AgentStreamEvent, error)
	Finish() []AgentStreamEvent
}

func (c *Client) consumeSSEStream(
	reqCtx context.Context,
	cancel context.CancelFunc,
	body io.Reader,
	maxRespBytes int64,
	maxFrameBytes int64,
	useResponses bool,
	secret string,
	emit func(AgentStreamEvent) error,
) error {
	var p streamParser
	if useResponses {
		p = NewResponsesStreamParser(secret)
	} else {
		p = NewChatStreamParser(secret)
	}

	// Guard each SSE read with an idle deadline: an upstream stall fails fast
	// instead of waiting out the (relaxed) overall request deadline.
	idleBody := llmclient.WrapIdleTimeout(body, cancel, streamIdleTimeout)
	err := llmclient.StreamSSE(reqCtx, idleBody, maxRespBytes, maxFrameBytes, "Agent", secret, func(evObj map[string]any) error {
		events, ferr := p.Feed(evObj)
		if ferr != nil {
			return ferr
		}
		for _, nev := range events {
			if eErr := emit(nev); eErr != nil {
				return eErr
			}
		}
		return nil
	})
	if err != nil {
		if idleBody.Expired() {
			return &TimeoutError{Err: err}
		}
		var toErr *llmclient.TimeoutError
		if errors.As(err, &toErr) {
			return &TimeoutError{Err: toErr.Err}
		}
		var llmErr *llmclient.Error
		if errors.As(err, &llmErr) {
			return &ClientError{Status: llmErr.Status, Message: llmErr.Message, Err: llmErr.Err}
		}
		return err
	}
	for _, nev := range p.Finish() {
		if eErr := emit(nev); eErr != nil {
			return eErr
		}
	}
	return nil
}
