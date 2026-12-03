package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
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
