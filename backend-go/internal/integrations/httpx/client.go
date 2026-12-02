package httpx

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"golang.org/x/sync/semaphore"
)

const (
	TimeoutUpstream        = "upstream"
	TimeoutProbe           = "probe"
	TimeoutPromptOptimizer = "prompt_optimizer"
	TimeoutVersionCheck    = "version_check"
	TimeoutNodeImage       = "nodeimage"
	TimeoutWebhook         = "webhook"
)

type poolKey struct {
	kind             string
	socks5Proxy      string
	disableRedirects bool
}

// TimeoutSpec describes connect/header/total timeouts for a ClientPool kind.
type TimeoutSpec struct {
	Total          time.Duration
	Dial           time.Duration
	ResponseHeader time.Duration
}

// ClientPool caches SSRF-safe HTTP transports and clients keyed by (kind, socks5Proxy, disableRedirects).
type ClientPool struct {
	cfg     *config.Config
	mu      sync.Mutex
	clients map[poolKey]*http.Client
	trKeys  map[transportKey]*http.Transport
}

type transportKey struct {
	kind        string
	socks5Proxy string
}

// NewClientPool creates a ClientPool configured from cfg.
func NewClientPool(cfg *config.Config) *ClientPool {
	return &ClientPool{
		cfg:     cfg,
		clients: make(map[poolKey]*http.Client),
		trKeys:  make(map[transportKey]*http.Transport),
	}
}

func timeoutSpecFor(kind string, cfg *config.Config) TimeoutSpec {
	switch kind {
	case TimeoutProbe:
		return TimeoutSpec{Total: 10 * time.Second, Dial: 5 * time.Second, ResponseHeader: 10 * time.Second}
	case TimeoutNodeImage:
		return TimeoutSpec{Total: 120 * time.Second, Dial: 10 * time.Second, ResponseHeader: 120 * time.Second}
	case TimeoutPromptOptimizer:
		sec := 60
		if cfg != nil && cfg.PromptOptimizerTimeoutSeconds > 0 {
			sec = cfg.PromptOptimizerTimeoutSeconds
		}
		total := time.Duration(sec) * time.Second
		dial := total
		if dial > 10*time.Second {
			dial = 10 * time.Second
		}
		return TimeoutSpec{Total: total, Dial: dial, ResponseHeader: total}
	case TimeoutVersionCheck:
		sec := 3.0
		if cfg != nil && cfg.VersionCheckTimeoutSecs > 0 {
			sec = cfg.VersionCheckTimeoutSecs
		}
		if sec < 0.1 {
			sec = 0.1
		}
		total := time.Duration(sec * float64(time.Second))
		return TimeoutSpec{Total: total, Dial: total, ResponseHeader: total}
	case TimeoutWebhook:
		sec := 10.0
		if cfg != nil && cfg.WebhookTimeoutSeconds > 0 {
			sec = cfg.WebhookTimeoutSeconds
		}
		if sec < 0.1 {
			sec = 0.1
		}
		total := time.Duration(sec * float64(time.Second))
		dial := total
		if dial > 10*time.Second {
			dial = 10 * time.Second
		}
		return TimeoutSpec{Total: total, Dial: dial, ResponseHeader: total}
	default: // TimeoutUpstream
		return TimeoutSpec{Total: 600 * time.Second, Dial: 30 * time.Second, ResponseHeader: 600 * time.Second}
	}
}

// Get returns a pooled *http.Client for timeoutKind and optional socks5Proxy.
func (p *ClientPool) Get(timeoutKind, socks5Proxy string, disableRedirects bool) (*http.Client, error) {
	if timeoutKind == "" {
		timeoutKind = TimeoutUpstream
	}
	proxyKey := strings.TrimSpace(socks5Proxy)
	cKey := poolKey{kind: timeoutKind, socks5Proxy: proxyKey, disableRedirects: disableRedirects}
	tKey := transportKey{kind: timeoutKind, socks5Proxy: proxyKey}

	p.mu.Lock()
	defer p.mu.Unlock()

	if c, ok := p.clients[cKey]; ok {
		return c, nil
	}

	// Retire transports for the same timeout kind with a stale proxy string.
	for k, tr := range p.trKeys {
		if k.kind == timeoutKind && k.socks5Proxy != proxyKey {
			tr.CloseIdleConnections()
			delete(p.trKeys, k)
			for ck := range p.clients {
				if ck.kind == timeoutKind && ck.socks5Proxy == k.socks5Proxy {
					delete(p.clients, ck)
				}
			}
		}
	}

	tr, ok := p.trKeys[tKey]
	spec := timeoutSpecFor(timeoutKind, p.cfg)
	if !ok {
		maxPerHost := 16
		maxConns := 64
		if p.cfg != nil {
			if p.cfg.AiohttpConnectionLimitHost > 0 {
				maxPerHost = p.cfg.AiohttpConnectionLimitHost
			}
			if p.cfg.AiohttpConnectionLimit > 0 {
				maxConns = p.cfg.AiohttpConnectionLimit
			}
		}
		var err error
		tr, err = newSafeTransport(TransportOptions{
			MaxConnsPerHost:       maxPerHost,
			MaxConns:              maxConns,
			DialTimeout:           spec.Dial,
			ResponseHeaderTimeout: spec.ResponseHeader,
			SOCKS5ProxyURL:        proxyKey,
		})
		if err != nil {
			return nil, err
		}
		p.trKeys[tKey] = tr
	}

	client := &http.Client{
		Transport: tr,
		Timeout:   spec.Total,
	}
	if disableRedirects {
		client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	p.clients[cKey] = client
	return client, nil
}

// Close closes idle connections on all pooled transports.
func (p *ClientPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tr := range p.trKeys {
		tr.CloseIdleConnections()
	}
	clear(p.trKeys)
	clear(p.clients)
}

// MemoryBudget coordinates bounded in-flight upstream download memory across tasks.
type MemoryBudget struct {
	limitBytes int64
	sem        *semaphore.Weighted
}

// NewMemoryBudget creates a MemoryBudget capped at max(limitBytes, 1).
func NewMemoryBudget(limitBytes int64) *MemoryBudget {
	if limitBytes <= 0 {
		return &MemoryBudget{}
	}
	return &MemoryBudget{
		limitBytes: limitBytes,
		sem:        semaphore.NewWeighted(limitBytes),
	}
}

// LimitBytes returns the configured byte budget.
func (b *MemoryBudget) LimitBytes() int64 {
	if b == nil {
		return 0
	}
	return b.limitBytes
}

// Reserve waits until bytes fit in the memory budget and returns a release closure.
func (b *MemoryBudget) Reserve(ctx context.Context, bytes int64) (func(), error) {
	if b == nil || b.sem == nil || bytes <= 0 {
		return func() {}, nil
	}
	if bytes > b.limitBytes {
		return nil, fmt.Errorf("requested %d bytes exceeds upstream memory budget of %d bytes", bytes, b.limitBytes)
	}
	if err := b.sem.Acquire(ctx, bytes); err != nil {
		return nil, err
	}
	return func() {
		b.sem.Release(bytes)
	}, nil
}
