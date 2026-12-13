package middleware

import (
	"net/netip"
	"sync"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/security"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
)

// RequestConfig holds request-path state derived from an immutable config
// snapshot: trusted proxy prefixes, allowed hosts, normalized public origin,
// and log-redaction secrets. Computing it is far too expensive to redo per
// request, so it is memoized per snapshot identity (configs are swapped by
// pointer and never mutated afterwards).
type RequestConfig struct {
	cfg                 *config.Config
	Networks            []netip.Prefix
	Secrets             []string
	ipAllowlist         []security.IPAllowlistRule
	allowedHosts        map[string]bool
	allowedHostsEntries int
	publicOrigin        string
	invalidPublicOrigin bool
}

var (
	derivedMu    sync.RWMutex
	derivedState *RequestConfig
)

// RequestConfigFor returns the memoized derived request state for cfg.
// Concurrent callers may race to recompute the same snapshot; the result is
// deterministic, so the last writer wins without observable difference.
func RequestConfigFor(cfg *config.Config) *RequestConfig {
	derivedMu.RLock()
	st := derivedState
	derivedMu.RUnlock()
	if st != nil && st.cfg == cfg {
		return st
	}
	st = computeRequestConfig(cfg)
	derivedMu.Lock()
	derivedState = st
	derivedMu.Unlock()
	return st
}

// ipRules returns the pre-parsed IP allowlist rules for this snapshot.
func (d *RequestConfig) ipRules() []security.IPAllowlistRule {
	return d.ipAllowlist
}

func computeRequestConfig(cfg *config.Config) *RequestConfig {
	return &RequestConfig{
		cfg:                 cfg,
		Networks:            security.ParseTrustedProxyNetworks(cfg.TrustedProxyIPs),
		Secrets:             cfg.ActiveSecretValues(),
		ipAllowlist:         security.ParseIPAllowlist(cfg.IPAllowlist),
		allowedHosts:        configuredAllowedHosts(cfg),
		allowedHostsEntries: len(validators.SplitAllowlist(cfg.AllowedHosts, ",")),
		publicOrigin:        configuredPublicOrigin(cfg),
		invalidPublicOrigin: hasInvalidPublicOrigin(cfg),
	}
}
