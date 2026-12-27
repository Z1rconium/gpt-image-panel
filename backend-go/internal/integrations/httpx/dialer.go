package httpx

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"golang.org/x/net/proxy"
)

// TransportOptions configures SSRF-guarded HTTP transport behavior.
type TransportOptions struct {
	MaxConnsPerHost       int
	MaxConns              int
	DialTimeout           time.Duration
	ResponseHeaderTimeout time.Duration
	TLSHandshakeTimeout   time.Duration
	SOCKS5ProxyURL        string
	AllowLoopbackTest     bool
	LookupIPAddr          func(context.Context, string) ([]net.IPAddr, error)
}

// NewSafeTransport creates a transport whose direct and proxied paths block private/non-global IPs
// and blocked hostnames (preventing DNS rebinding / TOCTOU attacks).
func NewSafeTransport(opts TransportOptions) *SafeTransport {
	tr, _ := newSafeTransport(opts)
	return tr
}

// NewSafeTransportWithError creates a safe transport and returns validation errors (e.g., invalid SOCKS5 proxy).
func NewSafeTransportWithError(opts TransportOptions) (*SafeTransport, error) {
	return newSafeTransport(opts)
}

func newSafeTransport(opts TransportOptions) (*SafeTransport, error) {
	maxConns := opts.MaxConnsPerHost
	if maxConns <= 0 {
		maxConns = 16
	}
	maxTotal := opts.MaxConns
	if maxTotal <= 0 {
		maxTotal = maxConns * 2
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	respHeaderTimeout := opts.ResponseHeaderTimeout
	if respHeaderTimeout <= 0 {
		respHeaderTimeout = 60 * time.Second
	}
	tlsTimeout := opts.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = 10 * time.Second
	}
	lookup := opts.LookupIPAddr
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	baseDialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}

	proxyFunc := proxyFromEnvironment
	dialCtx := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if opts.AllowLoopbackTest || IsTestLoopbackAllowed(addr) {
			return baseDialer.DialContext(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid target address %q: %w", addr, err)
		}
		normalizedHost := strings.TrimRight(strings.ToLower(host), ".")
		if validators.BlockedHostnames[normalizedHost] {
			return nil, fmt.Errorf("Blocked hostname: %s", normalizedHost)
		}

		// If host is already an IP literal, validate it directly.
		if ip := net.ParseIP(host); ip != nil {
			if validators.IsPrivateIP(ip.String()) {
				return nil, fmt.Errorf("Connection to private/internal IP blocked: %s", ip.String())
			}
			return baseDialer.DialContext(ctx, network, addr)
		}

		addrs, err := lookup(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("DNS lookup failed for %s: %w", host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("DNS resolution returned no results for: %s", host)
		}

		var safeAddrs []string
		for _, a := range addrs {
			ipStr := a.IP.String()
			if !validators.IsPrivateIP(ipStr) {
				safeAddrs = append(safeAddrs, ipStr)
			}
		}
		if len(safeAddrs) == 0 {
			return nil, fmt.Errorf("All resolved IPs for '%s' are private/internal — connection blocked", host)
		}

		var lastErr error
		for _, ipStr := range safeAddrs {
			conn, derr := baseDialer.DialContext(ctx, network, net.JoinHostPort(ipStr, port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}

	if proxyRaw := strings.TrimSpace(opts.SOCKS5ProxyURL); proxyRaw != "" {
		normProxy, err := validators.NormalizeSocks5ProxyURL(proxyRaw)
		if err != nil {
			return nil, err
		}
		u, err := url.Parse(normProxy)
		if err != nil {
			return nil, err
		}
		// Validate the configured proxy host at construction as an early error.
		// The guarded dialer installed below re-resolves and pins it on every
		// connection; SafeTransport independently pins the target address.
		if !opts.AllowLoopbackTest && !IsTestLoopbackAllowed(u.Host) {
			lookupCtx, cancel := context.WithTimeout(context.Background(), dialTimeout)
			err := validateSocks5ProxyHost(lookupCtx, u.Host, lookup)
			cancel()
			if err != nil {
				return nil, err
			}
		}
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{
				User:     u.User.Username(),
				Password: pw,
			}
		}
		// Resolve, validate, and pin the proxy hop on every new connection. The
		// target is pinned separately by SafeTransport.RoundTrip before SOCKS sees it.
		socksDialer, err := proxy.SOCKS5("tcp", u.Host, auth, guardedContextDialer{dialContext: dialCtx})
		if err != nil {
			return nil, fmt.Errorf("failed to create SOCKS5 dialer: %w", err)
		}
		proxyFunc = nil
		if cd, ok := socksDialer.(proxy.ContextDialer); ok {
			dialCtx = cd.DialContext
		} else {
			dialCtx = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return socksDialer.Dial(network, addr)
			}
		}
	}

	base := &http.Transport{
		Proxy: proxyFunc,
		// Custom DialContext/Proxy disable Go's automatic h2 negotiation;
		// opt back in so concurrent upstream generation multiplexes over one
		// TLS connection instead of filling MaxConnsPerHost.
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxTotal,
		MaxIdleConnsPerHost:   maxConns,
		MaxConnsPerHost:       maxConns,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: respHeaderTimeout,
		DialContext:           dialCtx,
	}
	return &SafeTransport{
		Transport:         base,
		lookup:            lookup,
		allowLoopbackTest: opts.AllowLoopbackTest,
		explicitProxy:     strings.TrimSpace(opts.SOCKS5ProxyURL) != "",
	}, nil
}

// validateSocks5ProxyHost applies the dial-time SSRF rules to the proxy
// address itself before the unguarded x/net/proxy dialer is installed.
func validateSocks5ProxyHost(ctx context.Context, hostport string, lookup func(context.Context, string) ([]net.IPAddr, error)) error {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return fmt.Errorf("invalid SOCKS5 proxy address %q: %w", hostport, err)
	}
	normalizedHost := strings.TrimRight(strings.ToLower(host), ".")
	if validators.BlockedHostnames[normalizedHost] {
		return fmt.Errorf("Blocked SOCKS5 proxy hostname: %s", normalizedHost)
	}
	if ip := net.ParseIP(host); ip != nil {
		if validators.IsPrivateIP(ip.String()) {
			return fmt.Errorf("Connection to private/internal SOCKS5 proxy IP blocked: %s", ip.String())
		}
		return nil
	}
	addrs, err := lookup(ctx, host)
	if err != nil {
		return fmt.Errorf("DNS lookup failed for SOCKS5 proxy %s: %w", host, err)
	}
	for _, a := range addrs {
		if !validators.IsPrivateIP(a.IP.String()) {
			return nil
		}
	}
	return fmt.Errorf("All resolved IPs for SOCKS5 proxy '%s' are private/internal — connection blocked", host)
}

type guardedContextDialer struct {
	dialContext func(context.Context, string, string) (net.Conn, error)
}

func (d guardedContextDialer) Dial(network, addr string) (net.Conn, error) {
	return d.dialContext(context.Background(), network, addr)
}

func (d guardedContextDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.dialContext(ctx, network, addr)
}
