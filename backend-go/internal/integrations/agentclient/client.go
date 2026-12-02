package agentclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

const (
	errorBodyMaxBytes      = 8 * 1024
	minTotalTimeoutSeconds = 180
)

var toolsUnsupportedHints = []string{"tool", "function", "stream"}

// RequestTotalTimeoutSeconds computes the request deadline matching backend/app/integrations/agent_client.py.
func RequestTotalTimeoutSeconds(timeoutSeconds int) int {
	return max(timeoutSeconds*3, minTotalTimeoutSeconds)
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
}

// NewClient constructs an agentclient.Client.
func NewClient(cfgStore *config.Store, pool *httpx.ClientPool) *Client {
	if pool == nil && cfgStore != nil {
		pool = httpx.NewClientPool(cfgStore.Load())
	}
	return &Client{cfgStore: cfgStore, pool: pool}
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
	endpoint, err := assistantclient.ValidateEndpoint(ctx, params.APIURL, normPath)
	if err != nil {
		return &ClientError{Status: http.StatusBadRequest, Message: err.Error(), Err: err}
	}
	targetURL, err := httpx.PrepareOutgoingURL(endpoint, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, false, nil)
	})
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

	if c.pool == nil {
		return errors.New("agent HTTP client pool is not configured")
	}
	httpClient, err := c.pool.Get(httpx.TimeoutUpstream, "", true)
	if err != nil {
		return err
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

	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(RequestTotalTimeoutSeconds(timeoutSec))*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if params.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+params.APIKey)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(err) {
			return &TimeoutError{Err: err}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &ClientError{
			Status:  http.StatusBadGateway,
			Message: redaction.RedactSensitiveText("Agent endpoint connection error: "+err.Error(), params.APIKey),
			Err:     err,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		errRaw, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyMaxBytes))
		errText := string(errRaw)
		if len(params.Tools) > 0 && looksLikeToolsUnsupported(resp.StatusCode, errText) {
			return &ToolsUnsupportedError{}
		}
		return &ClientError{
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("Agent endpoint returned HTTP %d", resp.StatusCode),
		}
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return c.consumeSSEStream(reqCtx, resp.Body, maxRespBytes, maxFrameBytes, useResponses, params.APIKey, emit)
	}

	// Non-streaming JSON body fallback when gateway ignored stream=true
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if rerr != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(rerr) {
			return &TimeoutError{Err: rerr}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &ClientError{Status: http.StatusBadGateway, Message: "Agent response read error", Err: rerr}
	}
	if int64(len(raw)) > maxRespBytes {
		return &ClientError{Status: http.StatusBadGateway, Message: fmt.Sprintf("Agent response exceeded %d bytes", maxRespBytes)}
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded == nil {
		return &ClientError{Status: http.StatusBadGateway, Message: "Agent endpoint returned a non-JSON response", Err: err}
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

type byteLimitReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (b *byteLimitReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, fmt.Errorf("Agent response stream exceeded byte limit")
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (c *Client) consumeSSEStream(
	reqCtx context.Context,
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

	lr := &byteLimitReader{r: body, remaining: maxRespBytes}
	scanner := bufio.NewScanner(lr)
	scanner.Buffer(make([]byte, 64*1024), int(max(64*1024, maxFrameBytes)))

	var dataLines []string
	flushFrame := func() (stop bool, err error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payloadStr := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payloadStr == "" {
			return false, nil
		}
		if payloadStr == "[DONE]" {
			return true, nil
		}
		var evObj map[string]any
		if uErr := json.Unmarshal([]byte(payloadStr), &evObj); uErr != nil || evObj == nil {
			return false, nil
		}
		events, ferr := p.Feed(evObj)
		if ferr != nil {
			return false, ferr
		}
		for _, nev := range events {
			if eErr := emit(nev); eErr != nil {
				return false, eErr
			}
		}
		return false, nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			stop, ferr := flushFrame()
			if ferr != nil {
				return ferr
			}
			if stop {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			if strings.HasPrefix(val, " ") {
				val = val[1:]
			}
			dataLines = append(dataLines, val)
		}
	}
	if serr := scanner.Err(); serr != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(serr) {
			return &TimeoutError{Err: serr}
		}
		if lr.exceeded {
			return &ClientError{Status: http.StatusBadGateway, Message: serr.Error(), Err: serr}
		}
		return &ClientError{Status: http.StatusBadGateway, Message: redaction.RedactSensitiveText("Agent response stream error: "+serr.Error(), secret), Err: serr}
	}
	if _, ferr := flushFrame(); ferr != nil {
		return ferr
	}
	for _, nev := range p.Finish() {
		if eErr := emit(nev); eErr != nil {
			return eErr
		}
	}
	return nil
}
