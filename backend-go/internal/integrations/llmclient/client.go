// Package llmclient provides the shared OpenAI-compatible HTTP transport, bounded JSON/SSE reading, and error mapping.
package llmclient

import (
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
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

// Client executes OpenAI-compatible JSON and SSE HTTP calls over a shared httpx.ClientPool.
type Client struct {
	cfgStore *config.Store
	pool     *httpx.ClientPool
}

// NewClient constructs an llmclient.Client.
func NewClient(cfgStore *config.Store, pool *httpx.ClientPool) *Client {
	if pool == nil && cfgStore != nil {
		pool = httpx.NewClientPool(cfgStore.Load())
	}
	return &Client{cfgStore: cfgStore, pool: pool}
}

// Pool returns the underlying httpx.ClientPool.
func (c *Client) Pool() *httpx.ClientPool {
	if c == nil {
		return nil
	}
	return c.pool
}

// JSONRequestParams configures one non-streaming JSON POST request.
type JSONRequestParams struct {
	TargetURL        string
	APIKey           string
	Body             []byte
	TimeoutKind      string
	TimeoutSeconds   int
	MaxResponseBytes int64
	Label            string
}

// StreamRequestParams configures one streaming POST request.
type StreamRequestParams struct {
	TargetURL         string
	APIKey            string
	Body              []byte
	TimeoutKind       string
	TimeoutSeconds    int
	ErrorBodyMaxBytes int64
	Label             string
}

func (c *Client) doPost(
	ctx context.Context,
	targetURL, apiKey string,
	body []byte,
	timeoutKind string,
	timeoutSeconds int,
	label string,
) (*http.Response, context.Context, context.CancelFunc, int, error) {
	if c == nil || c.pool == nil {
		return nil, nil, nil, 0, errors.New("HTTP client pool is not configured")
	}
	if timeoutKind == "" {
		timeoutKind = httpx.TimeoutUpstream
	}
	if strings.TrimSpace(label) == "" {
		label = "LLM upstream"
	}
	httpClient, err := c.pool.Get(timeoutKind, "", true)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 60
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, nil, nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	started := time.Now()
	resp, err := httpClient.Do(req)
	durationMs := int(time.Since(started).Milliseconds())
	if err != nil {
		defer cancel()
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(err) {
			return nil, nil, nil, durationMs, &TimeoutError{Message: label + " request timed out", Err: err}
		}
		if ctx.Err() != nil {
			return nil, nil, nil, durationMs, ctx.Err()
		}
		return nil, nil, nil, durationMs, &Error{
			Status:  http.StatusBadGateway,
			Message: label + " connection error: " + redaction.RedactSensitiveText(err.Error(), apiKey),
			Err:     err,
		}
	}
	return resp, reqCtx, cancel, durationMs, nil
}

// ReadBoundedJSON reads up to maxRespBytes from body and unmarshals a JSON object.
func ReadBoundedJSON(reqCtx context.Context, body io.Reader, maxRespBytes int64, label, secret string) (map[string]any, error) {
	if strings.TrimSpace(label) == "" {
		label = "LLM upstream"
	}
	rawResp, rerr := io.ReadAll(io.LimitReader(body, maxRespBytes+1))
	if rerr != nil {
		if reqCtx != nil && (reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(rerr)) {
			return nil, &TimeoutError{Message: label + " request timed out", Err: rerr}
		}
		return nil, &Error{
			Status:  http.StatusBadGateway,
			Message: label + " connection error: " + redaction.RedactSensitiveText(rerr.Error(), secret),
			Err:     rerr,
		}
	}
	if int64(len(rawResp)) > maxRespBytes {
		return nil, &Error{
			Status:  http.StatusBadGateway,
			Message: fmt.Sprintf("%s response exceeded %d bytes", label, maxRespBytes),
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawResp, &decoded); err != nil || decoded == nil {
		return nil, &Error{
			Status:  http.StatusBadGateway,
			Message: label + " returned non-JSON response",
			Err:     err,
		}
	}
	return decoded, nil
}

// PostJSON posts a non-streaming JSON request, validates status, and returns the decoded JSON object.
func (c *Client) PostJSON(ctx context.Context, params JSONRequestParams) (map[string]any, int, error) {
	label := params.Label
	if strings.TrimSpace(label) == "" {
		label = "LLM upstream"
	}
	resp, reqCtx, cancel, durationMs, err := c.doPost(
		ctx, params.TargetURL, params.APIKey, params.Body, params.TimeoutKind, params.TimeoutSeconds, label,
	)
	if err != nil {
		return nil, durationMs, err
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()

	maxBytes := params.MaxResponseBytes
	if maxBytes <= 0 {
		maxBytes = 4 * 1024 * 1024
	}
	rawResp, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if rerr != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(rerr) {
			return nil, durationMs, &TimeoutError{Message: label + " request timed out", Err: rerr}
		}
		return nil, durationMs, &Error{
			Status:  http.StatusBadGateway,
			Message: label + " connection error: " + redaction.RedactSensitiveText(rerr.Error(), params.APIKey),
			Err:     rerr,
		}
	}
	if int64(len(rawResp)) > maxBytes {
		return nil, durationMs, &Error{
			Status:  http.StatusBadGateway,
			Message: fmt.Sprintf("%s response exceeded %d bytes", label, maxBytes),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, durationMs, &Error{
			Status:  resp.StatusCode,
			RawBody: rawResp,
			Message: ExtractUpstreamErrorMessage(rawResp, resp.StatusCode, label, params.APIKey),
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawResp, &decoded); err != nil || decoded == nil {
		return nil, durationMs, &Error{
			Status:  http.StatusBadGateway,
			Message: label + " returned non-JSON response",
			Err:     err,
		}
	}
	return decoded, durationMs, nil
}

// PostStream opens a streaming POST response, mapping non-200 HTTP errors into *Error with RawBody.
func (c *Client) PostStream(ctx context.Context, params StreamRequestParams) (*http.Response, context.Context, context.CancelFunc, error) {
	label := params.Label
	if strings.TrimSpace(label) == "" {
		label = "LLM endpoint"
	}
	resp, reqCtx, cancel, _, err := c.doPost(
		ctx, params.TargetURL, params.APIKey, params.Body, params.TimeoutKind, params.TimeoutSeconds, label,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		maxErr := params.ErrorBodyMaxBytes
		if maxErr <= 0 {
			maxErr = 8 * 1024
		}
		errRaw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErr))
		_ = resp.Body.Close()
		cancel()
		return nil, nil, nil, &Error{
			Status:  resp.StatusCode,
			RawBody: errRaw,
			Message: fmt.Sprintf("%s returned HTTP %d", label, resp.StatusCode),
		}
	}
	return resp, reqCtx, cancel, nil
}
