package turnstile

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

// Verification represents the outcome of Cloudflare Turnstile siteverify.
type Verification struct {
	OK         bool
	ErrorCodes []string
}

// Active reports whether Turnstile verification is enabled and fully configured.
func Active(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.TurnstileEnabled && cfg.TurnstileSiteKey != "" && cfg.TurnstileSecretKey != ""
}

// Client verifies Cloudflare Turnstile tokens via HTTP POST.
type Client struct {
	httpClient *http.Client
}

// NewClient creates a Turnstile client with an optional custom http.Client.
// NewClientFromStore builds a Client over the shared SSRF-guarded HTTP pool
// (probe timeouts), instead of a fresh default-transport client per
// verification.
func NewClientFromStore(cfgStore *config.Store) *Client {
	pool := httpx.NewClientPool(nil, httpx.WithConfigStore(cfgStore))
	client, err := pool.Get(httpx.TimeoutProbe, "", true)
	if err != nil {
		return NewClient(nil)
	}
	return NewClient(client)
}

func NewClient(httpClient *http.Client) *Client {
	return &Client{httpClient: httpClient}
}

type siteverifyResponse struct {
	Success    bool     `json:"success"`
	ErrorCodes []string `json:"error-codes"`
}

// VerifyToken validates token against Turnstile siteverify.
// Network or HTTP errors fail closed (OK: false).
func (c *Client) VerifyToken(ctx context.Context, cfg *config.Config, token, clientIP string) Verification {
	if cfg == nil {
		return Verification{OK: false, ErrorCodes: []string{"verification_request_failed:missing config"}}
	}
	form := url.Values{}
	form.Set("secret", cfg.TurnstileSecretKey)
	form.Set("response", token)
	if clientIP != "" {
		form.Set("remoteip", clientIP)
	}

	timeout := time.Duration(max(1.0, cfg.TurnstileTimeoutSeconds) * float64(time.Second))
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.TurnstileVerifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Verification{OK: false, ErrorCodes: []string{fmt.Sprintf("verification_request_failed:%v", err)}}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	httpClient := c.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return Verification{OK: false, ErrorCodes: []string{fmt.Sprintf("verification_request_failed:%v", err)}}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return Verification{OK: false, ErrorCodes: []string{fmt.Sprintf("verification_request_failed:HTTP %d", resp.StatusCode)}}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return Verification{OK: false, ErrorCodes: []string{fmt.Sprintf("verification_request_failed:%v", err)}}
	}
	var parsed siteverifyResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Verification{OK: false, ErrorCodes: []string{fmt.Sprintf("verification_request_failed:%v", err)}}
	}
	return Verification{OK: parsed.Success, ErrorCodes: parsed.ErrorCodes}
}
