package httpx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSafeTransportSOCKSPinsTargetAndPreservesHost(t *testing.T) {
	originHosts := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHosts <- r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	proxy := startTestSOCKS5Proxy(t)
	tr := NewSafeTransport(TransportOptions{
		SOCKS5ProxyURL:    proxy.url,
		AllowLoopbackTest: true,
		LookupIPAddr: func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host != "public.example.com" {
				t.Errorf("unexpected lookup host %q", host)
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		},
	})
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	targetURL := "http://public.example.com:" + portOfURL(t, srv.URL) + "/resource"
	resp, err := client.Get(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	select {
	case got := <-proxy.targets:
		if got != srv.Listener.Addr().String() {
			t.Fatalf("SOCKS target = %q, want pinned %q", got, srv.Listener.Addr().String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SOCKS proxy did not receive a target")
	}
	select {
	case got := <-originHosts:
		if got != "public.example.com:"+portOfURL(t, srv.URL) {
			t.Fatalf("origin Host = %q, want original hostname", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("origin did not receive request")
	}
	if resp.Request == nil || resp.Request.URL.Hostname() != "public.example.com" {
		t.Fatalf("response request was not restored to original URL: %+v", resp.Request)
	}
}

func TestSafeTransportConnectPinsTargetButPreservesTLSServerName(t *testing.T) {
	t.Run("http", func(t *testing.T) { testPinnedConnect(t, false) })
	t.Run("https", func(t *testing.T) { testPinnedConnect(t, true) })
}

func testPinnedConnect(t *testing.T, secureProxy bool) {
	sniNames := make(chan string, 2)
	originHosts := make(chan string, 1)
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHosts <- r.Host
		w.WriteHeader(http.StatusOK)
	}))
	origin.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case sniNames <- hello.ServerName:
			default:
			}
			return nil, nil
		},
	}
	origin.StartTLS()

	connectTargets := make(chan string, 1)
	var relays sync.WaitGroup
	var relayMu sync.Mutex
	relaysClosing := false
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if secureProxy && (r.TLS == nil || r.TLS.ServerName != "proxy.example.com") {
			t.Error("CONNECT must use the proxy TLS identity")
		}
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		connectTargets <- r.Host
		target, err := net.DialTimeout("tcp", origin.Listener.Addr().String(), 2*time.Second)
		if err != nil {
			http.Error(w, "target unavailable", http.StatusBadGateway)
			return
		}
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = target.Close()
			return
		}
		_, _ = fmt.Fprint(client, "HTTP/1.1 200 OK\r\n\r\n")
		relayMu.Lock()
		if relaysClosing {
			relayMu.Unlock()
			_ = client.Close()
			_ = target.Close()
			return
		}
		relays.Add(2)
		relayMu.Unlock()
		go func() {
			defer relays.Done()
			_, _ = io.Copy(target, client)
			_ = target.Close()
			_ = client.Close()
		}()
		go func() {
			defer relays.Done()
			_, _ = io.Copy(client, target)
			_ = client.Close()
			_ = target.Close()
		}()
	}))

	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	if secureProxy {
		proxy.StartTLS()
		roots.AddCert(proxy.Certificate())
	} else {
		proxy.Start()
	}
	proxyURL, _ := url.Parse(proxy.URL)
	proxyURL.Host = net.JoinHostPort("proxy.example.com", proxyURL.Port())
	base := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != proxyURL.Host {
				return nil, fmt.Errorf("unexpected first hop: %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, proxy.Listener.Addr().String())
		},
		TLSClientConfig:     &tls.Config{RootCAs: roots},
		TLSHandshakeTimeout: 2 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	tr := &SafeTransport{
		Transport:         base,
		allowLoopbackTest: true,
		lookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host != "public.example.com" {
				t.Errorf("unexpected lookup host %q", host)
			}
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		},
	}
	defer func() {
		relayMu.Lock()
		relaysClosing = true
		relayMu.Unlock()
		tr.CloseIdleConnections()
		proxy.Close()
		origin.Close()
		done := make(chan struct{})
		go func() { relays.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("proxy relays did not stop")
		}
	}()

	targetURL := "https://public.example.com:" + portOfURL(t, origin.URL) + "/resource"
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	select {
	case got := <-connectTargets:
		if got != origin.Listener.Addr().String() {
			t.Fatalf("CONNECT target = %q, want pinned %q", got, origin.Listener.Addr().String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not receive CONNECT")
	}
	select {
	case got := <-sniNames:
		if got != "public.example.com" {
			t.Fatalf("TLS ServerName = %q, want original hostname", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TLS ClientHello did not arrive")
	}
	select {
	case got := <-originHosts:
		if got != "public.example.com:"+portOfURL(t, origin.URL) {
			t.Fatalf("origin Host = %q, want original hostname", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TLS origin did not receive request")
	}
	if resp.Request == nil || resp.Request.URL.Hostname() != "public.example.com" {
		t.Fatalf("response request was not restored to original URL: %+v", resp.Request)
	}
}

func TestPinProxiedRequestRevalidatesDNSAndPreservesOriginal(t *testing.T) {
	var calls atomic.Int32
	tr := &SafeTransport{
		Transport: &http.Transport{},
		lookup: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			switch calls.Add(1) {
			case 1:
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			case 2:
				return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
			case 3:
				return nil, nil
			default:
				return nil, errors.New("lookup failed")
			}
		},
	}
	defer tr.CloseIdleConnections()
	req := (&http.Request{URL: &url.URL{Scheme: "https", Host: "api.example.com"}}).WithContext(context.Background())
	pinned, serverName, cacheKey, needsTLS, err := tr.pinProxiedRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if pinned.URL.Host != "93.184.216.34:443" || pinned.Host != "api.example.com" || serverName != "api.example.com" || cacheKey != "api.example.com:443" || !needsTLS {
		t.Fatalf("unexpected pinned request state: URL=%v Host=%q serverName=%q key=%q tls=%v", pinned.URL, pinned.Host, serverName, cacheKey, needsTLS)
	}
	if req.URL.Host != "api.example.com" {
		t.Fatalf("original request was mutated: %v", req.URL)
	}
	if got := tr.tlsTransportFor(cacheKey, serverName).TLSClientConfig.ServerName; got != "api.example.com" {
		t.Fatalf("transport ServerName = %q", got)
	}
	for idx := 0; idx < 3; idx++ {
		if _, _, _, _, err := tr.pinProxiedRequest(req); err == nil {
			t.Fatalf("rebinding/empty/error lookup %d was accepted", idx+2)
		}
	}
}

func TestPinnedRequestKeepsOriginalHostForProxySelection(t *testing.T) {
	original := (&http.Request{URL: &url.URL{Scheme: "http", Host: "public.example.com:8080"}}).WithContext(context.Background())
	pinned := original.Clone(original.Context())
	pinned.URL.Host = "93.184.216.34:8080"
	pinned.Host = original.URL.Host
	wrapped := withOriginalProxyRequest(pinned, original)
	if wrapped.URL.Hostname() != "93.184.216.34" {
		t.Fatalf("outbound target was not pinned: %v", wrapped.URL)
	}
	proxyReq := originalRequestForProxy(wrapped)
	if proxyReq.URL.Host != "public.example.com:8080" {
		t.Fatalf("proxy selection host = %q, want original hostname", proxyReq.URL.Host)
	}
	if originalRequestForProxy(original) != original {
		t.Fatal("unwrapped request should retain its identity")
	}
}

func portOfURL(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(port) == "" {
		t.Fatalf("URL %q has no port", raw)
	}
	return port
}
