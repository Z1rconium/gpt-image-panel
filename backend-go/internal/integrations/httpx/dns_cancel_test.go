package httpx

import (
	"context"

	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

// TestClientPoolDNSCancelDoesNotWaitForSharedLookup pins the P2-3 cancel
// semantics: a caller whose deadline expires returns promptly while a slow
// shared lookup continues for the callers that can use it.
func TestClientPoolDNSCancelDoesNotWaitForSharedLookup(t *testing.T) {
	t.Parallel()

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	var lookups atomic.Int32
	lookupDone := make(chan struct{})
	pool := NewClientPool(
		cfg,
		WithLookupIPAddr(func(ctx context.Context, host string) ([]net.IPAddr, error) {
			if lookups.Add(1) == 1 {
				defer close(lookupDone)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(120 * time.Millisecond):
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
		}),
	)
	defer pool.Close()

	start := time.Now()
	cancelledCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	// The validation layer fail-opens on lookup errors (deliberate policy),
	// so assert the latency contract, not the validation outcome: the
	// cancelled caller must return while the shared lookup is still running,
	// not wait out the full query.
	if _, perr := pool.PrepareUpstreamURL(cancelledCtx, "https://slow-dns.example.org/v1/images", false); perr != nil {
		t.Fatalf("unexpected validation error: %v", perr)
	}
	elapsed := time.Since(start)
	if elapsed > 40*time.Millisecond {
		t.Fatalf("cancelled caller waited %v for the shared lookup; want <40ms", elapsed)
	}

	// The shared lookup is not cancelled by the caller: it finishes on its
	// own 120ms budget and the result lands in the cache for later callers.
	<-lookupDone
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if entryOK := func() bool {
			pool.dnsMu.RLock()
			defer pool.dnsMu.RUnlock()
			_, ok := pool.dnsCache["slow-dns.example.org"]
			return ok
		}(); entryOK {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, perr := pool.PrepareUpstreamURL(context.Background(), "https://slow-dns.example.org/v1/images", false); perr != nil {
		t.Fatalf("cached lookup after shared query finished: %v", perr)
	}
	if lookups.Load() != 1 {
		t.Fatalf("expected exactly one shared lookup, got %d", lookups.Load())
	}
}
