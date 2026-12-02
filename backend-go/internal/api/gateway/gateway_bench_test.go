package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func BenchmarkGatewayOverhead(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.AllowUnauthenticated = true
	gw := New(config.NewStore(cfg), u, nil)
	gwSrv := httptest.NewServer(gw.Handler())
	defer gwSrv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 64,
		},
	}

	b.Run("DirectUpstream", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			resp, err := client.Get(upstream.URL + "/api/ping")
			if err != nil {
				b.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	})

	b.Run("ThroughGoGateway", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			resp, err := client.Get(gwSrv.URL + "/api/ping")
			if err != nil {
				b.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	})
}

func TestGatewayAddedLatencyP50Under1ms(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	u, _ := url.Parse(upstream.URL)
	cfg, _ := config.Load(func(string) (string, bool) { return "", false })
	cfg.AllowUnauthenticated = true
	gw := New(config.NewStore(cfg), u, nil)
	gwSrv := httptest.NewServer(gw.Handler())
	defer gwSrv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 64,
		},
	}

	// Warmup
	for i := 0; i < 20; i++ {
		resp, err := client.Get(upstream.URL + "/api/ping")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		resp, err = client.Get(gwSrv.URL + "/api/ping")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}

	const samples = 200
	direct := make([]time.Duration, samples)
	viaGW := make([]time.Duration, samples)
	for i := 0; i < samples; i++ {
		start := time.Now()
		resp, err := client.Get(upstream.URL + "/api/ping")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		direct[i] = time.Since(start)

		start = time.Now()
		resp, err = client.Get(gwSrv.URL + "/api/ping")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		viaGW[i] = time.Since(start)
	}

	slices.Sort(direct)
	slices.Sort(viaGW)
	p50Direct := direct[samples/2]
	p50GW := viaGW[samples/2]
	added := p50GW - p50Direct
	t.Logf("gateway latency p50: direct=%v gateway=%v added=%v (race=%v)", p50Direct, p50GW, added, raceDetectorEnabled)
	if !raceDetectorEnabled && added >= time.Millisecond {
		t.Fatalf("gateway added p50 latency %v >= 1ms", added)
	}
}
