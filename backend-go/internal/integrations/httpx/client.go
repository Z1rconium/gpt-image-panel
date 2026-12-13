package httpx

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

const (
	TimeoutUpstream        = "upstream"
	TimeoutProbe           = "probe"
	TimeoutPromptOptimizer = "prompt_optimizer"
	TimeoutVersionCheck    = "version_check"
	TimeoutNodeImage       = "nodeimage"
	TimeoutWebhook         = "webhook"

	dnsValidationCacheTTL        = 5 * time.Second
	dnsValidationCacheMaxEntries = 256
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

// PoolOption configures ClientPool transport and test-adapter behavior.
type PoolOption func(*ClientPool)

// WithAllowLoopbackTest permits dialing loopback HTTP/HTTPS hosts on transports created by this pool.
func WithAllowLoopbackTest(allow bool) PoolOption {
	return func(p *ClientPool) {
		p.allowLoopbackTest = allow
	}
}

// WithConfigStore wires the pool to a config store so transports built after a
// hot reload follow the fresh settings; without a store the pool keeps the
// snapshot captured at construction.
func WithConfigStore(store *config.Store) PoolOption {
	return func(p *ClientPool) {
		p.cfgStore = store
	}
}

// WithLookupIPAddr injects a custom DNS resolver into transports and URL validation on this pool.
func WithLookupIPAddr(fn func(context.Context, string) ([]net.IPAddr, error)) PoolOption {
	return func(p *ClientPool) {
		p.lookupIPAddr = fn
	}
}

// WithTestOrigins configures explicit local httptest origins for example.com hosts and enables loopback dialing.
func WithTestOrigins(upstreamOrigin, webhookOrigin string) PoolOption {
	return func(p *ClientPool) {
		p.allowLoopbackTest = true
		p.hostRewrite = func(rawURL string) string {
			return RewriteExampleHostURL(rawURL, upstreamOrigin, webhookOrigin)
		}
		p.testOrigins = []string{strings.TrimSpace(upstreamOrigin), strings.TrimSpace(webhookOrigin)}
	}
}

// WithNowFunc overrides time lookup for ClientPool validation caches (primarily for tests).
func WithNowFunc(fn func() time.Time) PoolOption {
	return func(p *ClientPool) {
		if fn != nil {
			p.nowFn = fn
		}
	}
}

type dnsCacheEntry struct {
	ips       []string
	expiresAt time.Time
}

// ClientPool caches SSRF-safe HTTP transports and clients keyed by (kind, socks5Proxy, disableRedirects).
type ClientPool struct {
	cfg               *config.Config
	cfgStore          *config.Store
	allowLoopbackTest bool
	lookupIPAddr      func(context.Context, string) ([]net.IPAddr, error)
	hostRewrite       func(string) string
	testOrigins       []string
	nowFn             func() time.Time
	mu                sync.RWMutex
	clients           map[poolKey]*http.Client
	trKeys            map[transportKey]*http.Transport
	dnsMu             sync.RWMutex
	dnsCache          map[string]dnsCacheEntry
	dnsSF             singleflight.Group
}

type transportKey struct {
	kind        string
	socks5Proxy string
}

// NewClientPool creates a ClientPool configured from cfg and optional PoolOptions.
func NewClientPool(cfg *config.Config, opts ...PoolOption) *ClientPool {
	p := &ClientPool{
		cfg:      cfg,
		nowFn:    time.Now,
		clients:  make(map[poolKey]*http.Client),
		trKeys:   make(map[transportKey]*http.Transport),
		dnsCache: make(map[string]dnsCacheEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// currentCfg returns the freshest config snapshot available: the wired store
// when set, otherwise the construction snapshot.
func (p *ClientPool) currentCfg() *config.Config {
	if p.cfgStore != nil {
		return p.cfgStore.Load()
	}
	return p.cfg
}

// RewriteExampleHostURL rewrites example.com test hosts onto local upstreamOrigin / webhookOrigin bases.
func RewriteExampleHostURL(rawURL, upstreamOrigin, webhookOrigin string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	var targetEnv string
	switch strings.ToLower(u.Hostname()) {
	case "api.example.com", "cdn.example.com":
		targetEnv = strings.TrimSpace(upstreamOrigin)
	case "hooks.example.com":
		targetEnv = strings.TrimSpace(webhookOrigin)
	}
	if targetEnv == "" {
		return rawURL
	}
	target, err := url.Parse(targetEnv)
	if err != nil {
		return rawURL
	}
	u.Scheme = target.Scheme
	u.Host = target.Host
	basePath := strings.TrimRight(target.Path, "/")
	if basePath != "" {
		u.Path = basePath + u.Path
	}
	return u.String()
}

func isHTTPOrHTTPSLoopback(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

func (p *ClientPool) isAllowedTestOrigin(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	for _, orig := range p.testOrigins {
		if orig == "" {
			continue
		}
		if tu, terr := url.Parse(orig); terr == nil && tu.Host == u.Host {
			return true
		}
	}
	return false
}

func (p *ClientPool) now() time.Time {
	if p != nil && p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *ClientPool) resolveForValidation(ctx context.Context, host string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := p.now()
	key := strings.ToLower(strings.TrimSpace(host))

	p.dnsMu.RLock()
	if entry, ok := p.dnsCache[key]; ok && now.Before(entry.expiresAt) {
		p.dnsMu.RUnlock()
		return entry.ips, nil
	}
	p.dnsMu.RUnlock()

	val, err, _ := p.dnsSF.Do(key, func() (any, error) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		lookupFn := p.lookupIPAddr
		if lookupFn == nil {
			lookupFn = func(c context.Context, h string) ([]net.IPAddr, error) {
				return net.DefaultResolver.LookupIPAddr(c, h)
			}
		}
		addrs, err := lookupFn(rctx, host)
		if err != nil {
			return nil, err
		}
		ips := make([]string, 0, len(addrs))
		allPublic := len(addrs) > 0
		for _, a := range addrs {
			ipStr := a.IP.String()
			ips = append(ips, ipStr)
			if validators.IsPrivateIP(ipStr) {
				allPublic = false
			}
		}
		// Only cache positive public DNS results so errors and private-IP SSRF rejections re-resolve.
		if allPublic {
			exp := p.now().Add(dnsValidationCacheTTL)
			p.dnsMu.Lock()
			if len(p.dnsCache) >= dnsValidationCacheMaxEntries {
				// Evict a random quarter instead of clearing everything: a
				// full clear dumps the whole hot set on one overflow.
				drop := dnsValidationCacheMaxEntries / 4
				if drop < 1 {
					drop = 1
				}
				dropped := 0
				for k := range p.dnsCache {
					if dropped >= drop {
						break
					}
					delete(p.dnsCache, k)
					dropped++
				}
			}
			p.dnsCache[key] = dnsCacheEntry{ips: ips, expiresAt: exp}
			p.dnsMu.Unlock()
		}
		return ips, nil
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return val.([]string), nil
}

func (p *ClientPool) validatorLookupFn() func(context.Context, string) ([]string, error) {
	if p == nil {
		return nil
	}
	return p.resolveForValidation
}

// PrepareOutgoingURL applies pool test adapters when configured and otherwise runs validateFn / testhooks.
func (p *ClientPool) PrepareOutgoingURL(rawURL string, validateFn func(string) error) (string, error) {
	if p != nil {
		if p.hostRewrite != nil {
			rewritten := p.hostRewrite(rawURL)
			if rewritten != rawURL && (p.allowLoopbackTest || p.isAllowedTestOrigin(rewritten)) {
				return rewritten, nil
			}
		}
		if p.allowLoopbackTest && isHTTPOrHTTPSLoopback(rawURL) {
			return rawURL, nil
		}
	}
	return PrepareOutgoingURL(rawURL, validateFn)
}

// PrepareUpstreamURL validates and prepares an upstream API URL using this pool's policy.
func (p *ClientPool) PrepareUpstreamURL(ctx context.Context, rawURL string, allowQuery bool) (string, error) {
	lookup := p.validatorLookupFn()
	return p.PrepareOutgoingURL(rawURL, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, allowQuery, lookup)
	})
}

// PrepareImageURL validates and prepares an external image download URL using this pool's policy.
func (p *ClientPool) PrepareImageURL(ctx context.Context, rawURL string) (string, error) {
	lookup := p.validatorLookupFn()
	return p.PrepareOutgoingURL(rawURL, func(u string) error {
		return validators.ValidateImageURL(ctx, u, lookup)
	})
}

// PrepareWebhookURL validates and prepares a webhook delivery URL using this pool's policy.
func (p *ClientPool) PrepareWebhookURL(ctx context.Context, rawURL string) (string, error) {
	lookup := p.validatorLookupFn()
	return p.PrepareOutgoingURL(rawURL, func(u string) error {
		return validators.ValidateWebhookURL(ctx, u, lookup)
	})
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
	proxyKey, err := validators.NormalizeSocks5ProxyURL(socks5Proxy)
	if err != nil {
		return nil, err
	}
	cKey := poolKey{kind: timeoutKind, socks5Proxy: proxyKey, disableRedirects: disableRedirects}
	tKey := transportKey{kind: timeoutKind, socks5Proxy: proxyKey}

	p.mu.RLock()
	if c, ok := p.clients[cKey]; ok {
		p.mu.RUnlock()
		return c, nil
	}
	p.mu.RUnlock()

	p.mu.Lock()
	if c, ok := p.clients[cKey]; ok {
		p.mu.Unlock()
		return c, nil
	}

	var retired []*http.Transport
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
		tr, err = newSafeTransport(TransportOptions{
			MaxConnsPerHost:       maxPerHost,
			MaxConns:              maxConns,
			DialTimeout:           spec.Dial,
			ResponseHeaderTimeout: spec.ResponseHeader,
			SOCKS5ProxyURL:        proxyKey,
			AllowLoopbackTest:     p.allowLoopbackTest,
			LookupIPAddr:          p.lookupIPAddr,
		})
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		// shortcut: retains 1 active SOCKS5 proxy per timeoutKind (global proxy setting); upgrade to bounded LRU if per-preset proxies are added.
		if proxyKey != "" {
			for k, oldTr := range p.trKeys {
				if k.kind == timeoutKind && k.socks5Proxy != "" && k.socks5Proxy != proxyKey {
					retired = append(retired, oldTr)
					delete(p.trKeys, k)
					for ck := range p.clients {
						if ck.kind == timeoutKind && ck.socks5Proxy == k.socks5Proxy {
							delete(p.clients, ck)
						}
					}
				}
			}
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
	p.mu.Unlock()

	for _, oldTr := range retired {
		oldTr.CloseIdleConnections()
	}
	return client, nil
}

// Close closes idle connections on all pooled transports.
func (p *ClientPool) Close() {
	p.mu.Lock()
	transports := make([]*http.Transport, 0, len(p.trKeys))
	for _, tr := range p.trKeys {
		transports = append(transports, tr)
	}
	clear(p.trKeys)
	clear(p.clients)
	p.mu.Unlock()

	p.dnsMu.Lock()
	clear(p.dnsCache)
	p.dnsMu.Unlock()

	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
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
