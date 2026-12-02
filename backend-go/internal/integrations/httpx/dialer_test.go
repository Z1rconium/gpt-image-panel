package httpx

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSafeTransportBlocksPrivateAndBlockedHosts(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tr := NewSafeTransport(TransportOptions{
		LookupIPAddr: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			if host == "private.example.com" {
				return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
			}
			return nil, &net.DNSError{Err: "not found", Name: host}
		},
	})
	client := &http.Client{Transport: tr}

	if _, err := client.Get(srv.URL); err == nil {
		t.Fatal("expected loopback IP URL to be blocked")
	}
	if _, err := client.Get("http://localhost:8080/test"); err == nil || !strings.Contains(err.Error(), "Blocked hostname") {
		t.Fatalf("expected localhost blocked, got %v", err)
	}
	if _, err := client.Get("http://private.example.com/test"); err == nil || !strings.Contains(err.Error(), "private/internal") {
		t.Fatalf("expected private DNS resolution blocked, got %v", err)
	}
}
