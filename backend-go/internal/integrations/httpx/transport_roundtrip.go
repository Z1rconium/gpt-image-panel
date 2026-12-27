package httpx

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
)

const maxPinnedTLSHostTransports = 128

type originalProxyRequestKey struct{}

// withOriginalProxyRequest preserves the original hostname for NO_PROXY and
// proxy selection after the outbound URL has been pinned to an IP.
func withOriginalProxyRequest(pinned, original *http.Request) *http.Request {
	originalCopy := new(http.Request)
	*originalCopy = *original
	if original.URL != nil {
		urlCopy := *original.URL
		originalCopy.URL = &urlCopy
	}
	return pinned.WithContext(context.WithValue(pinned.Context(), originalProxyRequestKey{}, originalCopy))
}

func originalRequestForProxy(req *http.Request) *http.Request {
	if original, ok := req.Context().Value(originalProxyRequestKey{}).(*http.Request); ok && original != nil {
		return original
	}
	return req
}

func proxyFromEnvironment(req *http.Request) (*url.URL, error) {
	return http.ProxyFromEnvironment(originalRequestForProxy(req))
}

// SafeTransport pins proxied target addresses before net/http computes CONNECT
// or absolute-form request state. Direct requests retain the guarded dialer's
// existing multi-address behavior.
type SafeTransport struct {
	*http.Transport
	lookup            func(context.Context, string) ([]net.IPAddr, error)
	allowLoopbackTest bool
	explicitProxy     bool

	mu                sync.Mutex
	tlsTransports     map[string]*http.Transport
	tlsTransportOrder []string
}

func (s *SafeTransport) proxyRequired(req *http.Request) (bool, error) {
	if s.explicitProxy {
		return true, nil
	}
	if s.Proxy == nil {
		return false, nil
	}
	proxyURL, err := s.Proxy(req)
	if err != nil {
		return false, err
	}
	return proxyURL != nil, nil
}

func (s *SafeTransport) pinProxiedRequest(req *http.Request) (*http.Request, string, string, bool, error) {
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return req, "", "", false, nil
	}
	originalHost := req.URL.Hostname()
	if originalHost == "" {
		return nil, "", "", false, fmt.Errorf("request URL has no target hostname")
	}
	allowPrivate := s.allowLoopbackTest || IsTestLoopbackAllowed(req.URL.Host)
	normalizedHost := strings.TrimRight(strings.ToLower(originalHost), ".")
	if !allowPrivate && validators.BlockedHostnames[normalizedHost] {
		return nil, "", "", false, fmt.Errorf("Blocked hostname: %s", normalizedHost)
	}
	port := req.URL.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}

	selectedIP := ""
	if ip := net.ParseIP(originalHost); ip != nil {
		if !allowPrivate && validators.IsPrivateIP(ip.String()) {
			return nil, "", "", false, fmt.Errorf("Connection to private/internal IP blocked: %s", ip.String())
		}
		selectedIP = ip.String()
	} else {
		lookup := s.lookup
		if lookup == nil {
			lookup = net.DefaultResolver.LookupIPAddr
		}
		addrs, err := lookup(req.Context(), originalHost)
		if err != nil {
			return nil, "", "", false, fmt.Errorf("DNS lookup failed for %s: %w", originalHost, err)
		}
		if len(addrs) == 0 {
			return nil, "", "", false, fmt.Errorf("DNS resolution returned no results for: %s", originalHost)
		}
		for _, addr := range addrs {
			if addr.IP == nil || (!allowPrivate && validators.IsPrivateIP(addr.IP.String())) {
				return nil, "", "", false, fmt.Errorf("Connection to private/internal IP blocked for %s", originalHost)
			}
			if selectedIP == "" {
				selectedIP = addr.IP.String()
			}
		}
	}
	if selectedIP == "" {
		return nil, "", "", false, fmt.Errorf("DNS resolution returned no usable results for: %s", originalHost)
	}

	// Clone before net/http sees the request: CONNECT and absolute-form targets
	// are computed from this pinned URL. Host and TLS SNI remain the original name.
	pinned := req.Clone(req.Context())
	pinned.Host = req.Host
	if pinned.Host == "" {
		pinned.Host = req.URL.Host
	}
	pinned.URL.Host = net.JoinHostPort(selectedIP, port)
	cacheKey := net.JoinHostPort(originalHost, port)
	return pinned, originalHost, cacheKey, scheme == "https", nil
}

// On an HTTPS proxy route net/http uses DialTLSContext for the first hop,
// then TLSClientConfig for the origin after CONNECT. Keep the guarded TCP
// dialer and validate the outer certificate against the actual proxy address.
func proxyTLSDialer(tr *http.Transport) func(context.Context, string, string) (net.Conn, error) {
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	cfg := tr.TLSClientConfig.Clone()
	cfg.NextProtos = []string{"http/1.1"} // net/http sends an HTTP/1.1 CONNECT
	timeout := tr.TLSHandshakeTimeout
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		outer := cfg.Clone()
		outer.ServerName = host
		secure := tls.Client(conn, outer)
		if err := secure.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return secure, nil
	}
}

func (s *SafeTransport) tlsTransportFor(cacheKey, serverName string) *http.Transport {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tr := s.tlsTransports[cacheKey]; tr != nil {
		return tr
	}
	tr := s.Transport.Clone()
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	} else {
		tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	}
	// Only proxied HTTPS requests reach this clone. HTTP and SOCKS proxies
	// have a plaintext first hop, so net/http skips the TLS dialer for them.
	if tr.Proxy != nil {
		tr.DialTLSContext = proxyTLSDialer(tr)
	}
	tr.TLSClientConfig.ServerName = serverName
	if s.tlsTransports == nil {
		s.tlsTransports = make(map[string]*http.Transport)
	}
	if len(s.tlsTransports) >= maxPinnedTLSHostTransports && len(s.tlsTransportOrder) > 0 {
		oldest := s.tlsTransportOrder[0]
		s.tlsTransportOrder = s.tlsTransportOrder[1:]
		if old := s.tlsTransports[oldest]; old != nil {
			old.CloseIdleConnections()
		}
		delete(s.tlsTransports, oldest)
	}
	s.tlsTransports[cacheKey] = tr
	s.tlsTransportOrder = append(s.tlsTransportOrder, cacheKey)
	return tr
}

func (s *SafeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return s.Transport.RoundTrip(req)
	}
	proxied, err := s.proxyRequired(req)
	if err != nil {
		return nil, err
	}
	if !proxied {
		return s.Transport.RoundTrip(req)
	}
	pinned, serverName, cacheKey, needsTLS, err := s.pinProxiedRequest(req)
	if err != nil {
		return nil, err
	}
	tr := s.Transport
	if needsTLS {
		tr = s.tlsTransportFor(cacheKey, serverName)
	}
	resp, err := tr.RoundTrip(withOriginalProxyRequest(pinned, req))
	if resp != nil {
		// Redirect resolution and caller-visible request state must use the
		// original URL, not the internal pinned address.
		resp.Request = req
	}
	return resp, err
}

func (s *SafeTransport) CloseIdleConnections() {
	s.Transport.CloseIdleConnections()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tr := range s.tlsTransports {
		tr.CloseIdleConnections()
	}
	clear(s.tlsTransports)
	s.tlsTransportOrder = nil
}
