package httpx

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func TestClientPoolRedirectsAndBudget(t *testing.T) {
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := NewClientPool(cfg)
	defer pool.Close()

	c1, err := pool.Get(TimeoutUpstream, "", false)
	if err != nil {
		t.Fatalf("get upstream client: %v", err)
	}
	c2, err := pool.Get(TimeoutUpstream, "", true)
	if err != nil {
		t.Fatalf("get no-redirect client: %v", err)
	}
	if c1 == c2 {
		t.Fatal("expected distinct http.Client instances for different disableRedirects flags")
	}
	if c1.Transport != c2.Transport {
		t.Fatal("expected shared Transport for identical kind and proxy")
	}
	if c2.CheckRedirect == nil || c2.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("expected CheckRedirect to block redirects")
	}

	// Bad SOCKS5 proxy must be rejected cleanly
	if _, err := pool.Get(TimeoutUpstream, "http://127.0.0.1:1080", false); err == nil {
		t.Fatal("expected invalid socks5 proxy error")
	}

	// MemoryBudget enforces limit and releases properly
	budget := NewMemoryBudget(100)
	rel, err := budget.Reserve(context.Background(), 60)
	if err != nil {
		t.Fatalf("reserve 60: %v", err)
	}
	if _, err := budget.Reserve(context.Background(), 120); err == nil {
		t.Fatal("expected over-budget error")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := budget.Reserve(ctx, 50); err == nil {
		t.Fatal("expected timeout when exceeding available budget")
	}
	rel()
	rel2, err := budget.Reserve(context.Background(), 50)
	if err != nil {
		t.Fatalf("reserve 50 after release: %v", err)
	}
	rel2()
}

func TestSafeTransportLoopbackBlockedWithoutTesthooks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tr, err := NewSafeTransportWithError(TransportOptions{MaxConnsPerHost: 4})
	if err != nil {
		t.Fatalf("new safe transport: %v", err)
	}
	client := &http.Client{Transport: tr}
	if _, err := client.Get(srv.URL); err == nil {
		t.Fatal("expected SSRF dialer to block loopback URL")
	}
}

func TestClientPoolWithTestOriginsAdapter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := NewClientPool(cfg, WithTestOrigins(srv.URL, srv.URL))
	defer pool.Close()

	target, err := pool.PrepareUpstreamURL(context.Background(), "https://api.example.com/v1/images/generations", false)
	if err != nil {
		t.Fatalf("PrepareUpstreamURL failed: %v", err)
	}
	client, err := pool.Get(TimeoutUpstream, "", true)
	if err != nil {
		t.Fatalf("pool.Get failed: %v", err)
	}
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s failed: %v", target, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// Non-rewritten private IP must still be rejected by validation.
	if _, err := pool.PrepareUpstreamURL(context.Background(), "https://169.254.169.254/latest", false); err == nil {
		t.Fatal("expected private IP validation failure")
	}
}

type testSOCKS5Proxy struct {
	addr    string
	url     string
	dials   atomic.Int64
	active  atomic.Int64
	targets chan string
}

func startTestSOCKS5Proxy(tb testing.TB) *testSOCKS5Proxy {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen socks5 test proxy: %v", err)
	}
	p := &testSOCKS5Proxy{
		addr:    ln.Addr().String(),
		url:     "socks5://" + ln.Addr().String(),
		targets: make(chan string, 32),
	}

	var mu sync.Mutex
	conns := make(map[net.Conn]struct{})
	trackConn := func(c net.Conn) {
		mu.Lock()
		conns[c] = struct{}{}
		mu.Unlock()
	}
	untrackConn := func(c net.Conn) {
		mu.Lock()
		delete(conns, c)
		mu.Unlock()
	}

	var wg sync.WaitGroup
	tb.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			cc, err := ln.Accept()
			if err != nil {
				return
			}
			trackConn(cc)
			wg.Add(1)
			go func(clientConn net.Conn) {
				defer wg.Done()
				defer func() {
					untrackConn(clientConn)
					_ = clientConn.Close()
				}()

				var authHdr [2]byte
				if _, err := io.ReadFull(clientConn, authHdr[:]); err != nil || authHdr[0] != 0x05 {
					return
				}
				methods := make([]byte, int(authHdr[1]))
				if _, err := io.ReadFull(clientConn, methods); err != nil {
					return
				}
				if _, err := clientConn.Write([]byte{0x05, 0x00}); err != nil {
					return
				}

				var reqHdr [4]byte
				if _, err := io.ReadFull(clientConn, reqHdr[:]); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
					return
				}
				var host string
				switch reqHdr[3] {
				case 0x01:
					var ip4 [4]byte
					if _, err := io.ReadFull(clientConn, ip4[:]); err != nil {
						return
					}
					host = net.IP(ip4[:]).String()
				case 0x03:
					var lnBuf [1]byte
					if _, err := io.ReadFull(clientConn, lnBuf[:]); err != nil {
						return
					}
					dom := make([]byte, int(lnBuf[0]))
					if _, err := io.ReadFull(clientConn, dom); err != nil {
						return
					}
					host = string(dom)
				case 0x04:
					var ip6 [16]byte
					if _, err := io.ReadFull(clientConn, ip6[:]); err != nil {
						return
					}
					host = net.IP(ip6[:]).String()
				default:
					return
				}
				var portBuf [2]byte
				if _, err := io.ReadFull(clientConn, portBuf[:]); err != nil {
					return
				}
				port := binary.BigEndian.Uint16(portBuf[:])
				targetAddr := net.JoinHostPort(host, strconv.Itoa(int(port)))
				select {
				case p.targets <- targetAddr:
				default:
				}

				targetConn, err := net.DialTimeout("tcp", targetAddr, 5*time.Second)
				if err != nil {
					_, _ = clientConn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				trackConn(targetConn)
				defer func() {
					untrackConn(targetConn)
					_ = targetConn.Close()
				}()

				p.dials.Add(1)
				if _, err := clientConn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}

				p.active.Add(1)
				defer p.active.Add(-1)

				var relayWG sync.WaitGroup
				relayWG.Add(2)
				go func() {
					defer relayWG.Done()
					_, _ = io.Copy(targetConn, clientConn)
					_ = targetConn.Close()
				}()
				go func() {
					defer relayWG.Done()
					_, _ = io.Copy(clientConn, targetConn)
					_ = clientConn.Close()
				}()
				relayWG.Wait()
			}(cc)
		}
	}()

	return p
}

func mustHTTPGetOK(tb testing.TB, client *http.Client, targetURL string) {
	tb.Helper()
	resp, err := client.Get(targetURL)
	if err != nil {
		tb.Fatalf("GET %s failed: %v", targetURL, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		tb.Fatalf("GET %s status=%d, want 200", targetURL, resp.StatusCode)
	}
}

func TestClientPoolDirectAndProxyCoexistAndReuseConnections(t *testing.T) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	proxy := startTestSOCKS5Proxy(t)

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := NewClientPool(cfg, WithAllowLoopbackTest(true))
	defer pool.Close()

	var firstProxyClient, firstDirectClient *http.Client
	for i := 0; i < 10; i++ {
		pc, err := pool.Get(TimeoutUpstream, proxy.url, true)
		if err != nil {
			t.Fatalf("round %d proxy Get: %v", i, err)
		}
		mustHTTPGetOK(t, pc, srv.URL)

		dc, err := pool.Get(TimeoutUpstream, "", true)
		if err != nil {
			t.Fatalf("round %d direct Get: %v", i, err)
		}
		mustHTTPGetOK(t, dc, srv.URL)

		if i == 0 {
			firstProxyClient = pc
			firstDirectClient = dc
			if firstProxyClient.Transport == firstDirectClient.Transport {
				t.Fatal("expected distinct Transports for proxied and direct clients")
			}
		} else {
			if pc != firstProxyClient || pc.Transport != firstProxyClient.Transport {
				t.Fatalf("round %d: proxied client/transport not reused", i)
			}
			if dc != firstDirectClient || dc.Transport != firstDirectClient.Transport {
				t.Fatalf("round %d: direct client/transport not reused", i)
			}
		}
	}

	if got := proxy.dials.Load(); got != 1 {
		t.Fatalf("proxy dials=%d, want 1", got)
	}
	if got := newConns.Load(); got > 2 {
		t.Fatalf("server newConns=%d, want <= 2 (1 direct + 1 proxied)", got)
	}
}

func TestClientPoolProxySwitchRetiresOldAndPreservesDirect(t *testing.T) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	proxyA := startTestSOCKS5Proxy(t)
	proxyB := startTestSOCKS5Proxy(t)

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := NewClientPool(cfg, WithAllowLoopbackTest(true))
	defer pool.Close()

	cProxyA, err := pool.Get(TimeoutUpstream, proxyA.url, true)
	if err != nil {
		t.Fatalf("get proxyA: %v", err)
	}
	mustHTTPGetOK(t, cProxyA, srv.URL)
	if got := proxyA.active.Load(); got != 1 {
		t.Fatalf("proxyA active=%d, want 1", got)
	}

	cDirect, err := pool.Get(TimeoutUpstream, "", true)
	if err != nil {
		t.Fatalf("get direct: %v", err)
	}
	mustHTTPGetOK(t, cDirect, srv.URL)

	// Normalized equivalent URL must hit the exact same cached client/transport without new dials.
	cProxyANorm, err := pool.Get(TimeoutUpstream, strings.ToUpper(proxyA.url)+"/", true)
	if err != nil {
		t.Fatalf("get normalized proxyA: %v", err)
	}
	if cProxyANorm != cProxyA || cProxyANorm.Transport != cProxyA.Transport {
		t.Fatal("expected normalized proxy URL to reuse existing client and transport")
	}
	if got := proxyA.dials.Load(); got != 1 {
		t.Fatalf("proxyA dials=%d after normalized lookup, want 1", got)
	}

	// Invalid proxy URL must fail cleanly without evicting healthy proxyA or direct entries.
	if _, err := pool.Get(TimeoutUpstream, "http://127.0.0.1:1080", true); err == nil {
		t.Fatal("expected invalid socks5 proxy error")
	}
	if gotProxyA, err := pool.Get(TimeoutUpstream, proxyA.url, true); err != nil || gotProxyA != cProxyA {
		t.Fatalf("expected proxyA client preserved after invalid proxy Get (got %v, err=%v)", gotProxyA == cProxyA, err)
	}
	if gotDirect, err := pool.Get(TimeoutUpstream, "", true); err != nil || gotDirect != cDirect {
		t.Fatalf("expected direct client preserved after invalid proxy Get (got %v, err=%v)", gotDirect == cDirect, err)
	}
	if got := proxyA.active.Load(); got != 1 {
		t.Fatalf("proxyA active=%d after invalid proxy Get, want 1", got)
	}

	connsBeforeSwitch := newConns.Load()

	// Switching to proxyB must retire proxyA's idle connections while preserving direct "".
	cProxyB, err := pool.Get(TimeoutUpstream, proxyB.url, true)
	if err != nil {
		t.Fatalf("get proxyB: %v", err)
	}
	mustHTTPGetOK(t, cProxyB, srv.URL)

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if proxyA.active.Load() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := proxyA.active.Load(); got != 0 {
		t.Fatalf("proxyA active=%d after switching to proxyB, want 0", got)
	}

	connsAfterProxyB := newConns.Load()
	gotDirect, err := pool.Get(TimeoutUpstream, "", true)
	if err != nil {
		t.Fatalf("get direct after proxy switch: %v", err)
	}
	if gotDirect != cDirect {
		t.Fatal("expected direct client pointer to remain unchanged after proxy switch")
	}
	mustHTTPGetOK(t, gotDirect, srv.URL)
	if newConns.Load() != connsAfterProxyB {
		t.Fatalf("expected direct GET to reuse existing connection (before=%d, after=%d, initial=%d)", connsAfterProxyB, newConns.Load(), connsBeforeSwitch)
	}

	pool.mu.Lock()
	trCount := len(pool.trKeys)
	pool.mu.Unlock()
	if trCount != 2 {
		t.Fatalf("len(pool.trKeys)=%d, want 2 (1 direct + 1 active proxy)", trCount)
	}
}

func TestClientPoolDirectSSRFUnchangedWhenProxyActive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := NewClientPool(cfg)
	defer pool.Close()

	if _, err := pool.Get(TimeoutUpstream, "socks5://1.2.3.4:1080", true); err != nil {
		t.Fatalf("get proxied client: %v", err)
	}
	direct, err := pool.Get(TimeoutUpstream, "", true)
	if err != nil {
		t.Fatalf("get direct client: %v", err)
	}
	if _, err := direct.Get(srv.URL); err == nil {
		t.Fatal("expected direct client SSRF dialer to block loopback URL even when proxy entry is active")
	}
}

func TestClientPoolConcurrentAlternatingAndClose(t *testing.T) {
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	pool := NewClientPool(cfg)
	defer pool.Close()

	const workers = 16
	const iters = 100
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				switch (id + i) % 6 {
				case 0:
					_, _ = pool.Get(TimeoutUpstream, "", true)
				case 1:
					_, _ = pool.Get(TimeoutUpstream, "", false)
				case 2:
					_, _ = pool.Get(TimeoutUpstream, "socks5://1.2.3.4:1080", true)
				case 3:
					_, _ = pool.Get(TimeoutUpstream, "socks5://1.2.3.4:1081", true)
				case 4:
					_, _ = pool.Get(TimeoutUpstream, "http://127.0.0.1:1080", true)
				case 5:
					if i%20 == 0 {
						pool.Close()
					} else {
						_, _ = pool.Get(TimeoutProbe, "", true)
					}
				}
			}
		}(w)
	}
	wg.Wait()
}

func BenchmarkClientPoolGetAlternating(b *testing.B) {
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		b.Fatalf("load config: %v", err)
	}

	b.Run("Serial", func(b *testing.B) {
		pool := NewClientPool(cfg)
		defer pool.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := pool.Get(TimeoutUpstream, "socks5://1.2.3.4:1080", true); err != nil {
				b.Fatalf("proxy Get: %v", err)
			}
			if _, err := pool.Get(TimeoutUpstream, "", true); err != nil {
				b.Fatalf("direct Get: %v", err)
			}
		}
	})

	b.Run("Parallel", func(b *testing.B) {
		pool := NewClientPool(cfg)
		defer pool.Close()
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := pool.Get(TimeoutUpstream, "socks5://1.2.3.4:1080", true); err != nil {
					b.Fatalf("proxy Get: %v", err)
				}
				if _, err := pool.Get(TimeoutUpstream, "", true); err != nil {
					b.Fatalf("direct Get: %v", err)
				}
			}
		})
	})
}

func BenchmarkClientPoolRoundTripAlternating(b *testing.B) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	proxy := startTestSOCKS5Proxy(b)

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		b.Fatalf("load config: %v", err)
	}
	pool := NewClientPool(cfg, WithAllowLoopbackTest(true))
	defer pool.Close()

	newConns.Store(0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pc, err := pool.Get(TimeoutUpstream, proxy.url, true)
		if err != nil {
			b.Fatalf("proxy Get: %v", err)
		}
		resp, err := pc.Get(srv.URL)
		if err != nil {
			b.Fatalf("proxy GET: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		dc, err := pool.Get(TimeoutUpstream, "", true)
		if err != nil {
			b.Fatalf("direct Get: %v", err)
		}
		resp, err = dc.Get(srv.URL)
		if err != nil {
			b.Fatalf("direct GET: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	b.StopTimer()
	b.ReportMetric(float64(newConns.Load())/float64(b.N), "dials/op")
}

func TestClientPoolDNSValidationCacheSingleflightAndTTL(t *testing.T) {
	t.Parallel()

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	nowMu := sync.Mutex{}
	nowVal := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var lookups atomic.Int32
	gate := make(chan struct{})
	var mode atomic.Int32 // 0: public IP, 1: private IP, 2: error

	pool := NewClientPool(
		cfg,
		WithNowFunc(func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return nowVal
		}),
		WithLookupIPAddr(func(ctx context.Context, host string) ([]net.IPAddr, error) {
			n := lookups.Add(1)
			if n == 1 {
				<-gate
			}
			switch mode.Load() {
			case 1:
				return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
			case 2:
				return nil, context.DeadlineExceeded
			default:
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
		}),
	)
	defer pool.Close()

	// Concurrent callers coalesce via singleflight.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, uerr := pool.PrepareUpstreamURL(context.Background(), "https://public.example.org/v1/images", false)
			errs <- uerr
		}()
	}
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for uerr := range errs {
		if uerr != nil {
			t.Fatalf("concurrent PrepareUpstreamURL failed: %v", uerr)
		}
	}
	if lookups.Load() != 1 {
		t.Fatalf("lookups after singleflight=%d want 1", lookups.Load())
	}

	// Within 5s TTL, subsequent calls hit cache.
	if _, err := pool.PrepareUpstreamURL(context.Background(), "https://PUBLIC.example.org/v1/images", false); err != nil {
		t.Fatalf("cached PrepareUpstreamURL failed: %v", err)
	}
	if lookups.Load() != 1 {
		t.Fatalf("expected cache hit within TTL, lookups=%d", lookups.Load())
	}

	// Past 5s TTL, private IP rejection is NOT cached and re-resolves on next call.
	nowMu.Lock()
	nowVal = nowVal.Add(dnsValidationCacheTTL + time.Second)
	nowMu.Unlock()
	mode.Store(1)
	if _, err := pool.PrepareUpstreamURL(context.Background(), "https://private.example.org/v1/images", false); err == nil {
		t.Fatal("expected private IP validation failure")
	}
	mode.Store(0)
	if _, err := pool.PrepareUpstreamURL(context.Background(), "https://private.example.org/v1/images", false); err != nil {
		t.Fatalf("expected private IP not to be cached, got err=%v", err)
	}

	// Lookup errors fail closed and are NOT cached; the next lookup can use a recovered answer.
	mode.Store(2)
	beforeErrLookups := lookups.Load()
	if _, err := pool.PrepareUpstreamURL(context.Background(), "https://err.example.org/v1/images", false); err == nil {
		t.Fatal("expected lookup error to reject validation")
	}
	if lookups.Load() != beforeErrLookups+1 {
		t.Fatalf("expected lookup attempt during mode 2, got %d -> %d", beforeErrLookups, lookups.Load())
	}
	mode.Store(0)
	if _, err := pool.PrepareUpstreamURL(context.Background(), "https://err.example.org/v1/images", false); err != nil {
		t.Fatalf("expected recovered lookup not to be cached as an error, got err=%v", err)
	}
	if lookups.Load() != beforeErrLookups+2 {
		t.Fatalf("expected uncached re-lookup after error, got %d -> %d", beforeErrLookups, lookups.Load())
	}
}
