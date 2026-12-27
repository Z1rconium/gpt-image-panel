package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

func TestBuildAssistantModelsURLPathTable(t *testing.T) {
	cases := []struct {
		apiURL string
		want   string
	}{
		{"https://api.example.com", "https://api.example.com/v1/models"},
		{"https://api.example.com/v1", "https://api.example.com/v1/models"},
		{"https://api.example.com/v1/", "https://api.example.com/v1/models"},
		{"https://api.example.com/v1/chat/completions", "https://api.example.com/v1/models"},
		{"https://api.example.com/v1/responses/", "https://api.example.com/v1/models"},
		{"https://api.example.com/relay/team/v1/responses", "https://api.example.com/relay/team/v1/models"},
		{"https://api.example.com/relay/team/v1", "https://api.example.com/relay/team/v1/models"},
		{"https://api.example.com/relay/chat/completions", "https://api.example.com/relay/v1/models"},
		{"https://api.example.com/relay/responses", "https://api.example.com/relay/v1/models"},
	}
	for _, tc := range cases {
		got, err := BuildAssistantModelsURL(tc.apiURL)
		if err != nil {
			t.Fatalf("BuildAssistantModelsURL(%q) error: %v", tc.apiURL, err)
		}
		if got != tc.want {
			t.Fatalf("BuildAssistantModelsURL(%q) = %q, want %q", tc.apiURL, got, tc.want)
		}
	}

	// A list endpoint must never be rewritten onto a chat path by NormalizeAPIPath.
	if got, err := BuildAssistantModelsURL("https://api.example.com/relay/responses"); err != nil || strings.Contains(got, "chat/completions") {
		t.Fatalf("model list path was rewritten onto a chat path: %q err=%v", got, err)
	}

	if _, err := BuildAssistantModelsURL("  "); err == nil {
		t.Fatal("expected an error for an empty assistant URL")
	}
	if _, err := BuildAssistantModelsURL("http://api.example.com/v1"); err == nil {
		t.Fatal("expected an error for a non-HTTPS assistant URL")
	}
}

func TestExtractModelIDsFiltersDeduplicatesAndSorts(t *testing.T) {
	payload := `{"object":"list","data":[
		{"id":"org/model-b"},
		{"id":"  model-a  "},
		{"id":"org/model-b"},
		{"id":"MODEL-a"},
		{"id":""},
		{"id":"   "},
		{"id":"bad\nid"},
		{"id":"bad\u0000id"},
		{"id":123},
		{"object":"model"},
		{"id":"relay:model-c-2024-01-01"},
		{"id":"` + strings.Repeat("x", ModelsMaxIDLength+1) + `"},
		{"id":"` + strings.Repeat("y", ModelsMaxIDLength) + `"}
	]}`
	ids, err := ExtractModelIDs([]byte(payload))
	if err != nil {
		t.Fatalf("ExtractModelIDs error: %v", err)
	}
	want := []string{"MODEL-a", "model-a", "org/model-b", "relay:model-c-2024-01-01", strings.Repeat("y", ModelsMaxIDLength)}
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids[%d] = %q, want %q (full: %v)", i, ids[i], want[i], ids)
		}
	}

	empty, err := ExtractModelIDs([]byte(`{"data":[]}`))
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty list = %v, err = %v; want a non-nil empty slice", empty, err)
	}

	for _, bad := range []string{
		`{}`,
		`{"data":null}`,
		`{"data":{}}`,
		`{"data":"models"}`,
		`not json`,
		``,
	} {
		_, err := ExtractModelIDs([]byte(bad))
		var modelsErr *ModelsError
		if !errors.As(err, &modelsErr) || modelsErr.Code != ModelsCodeInvalidResponse {
			t.Fatalf("payload %q: err = %v, want invalid_response", bad, err)
		}
	}
}

// requestCapture records the last request from the httptest handler, which
// runs on its own goroutine.
type requestCapture struct {
	mu     sync.Mutex
	method string
	path   string
	authz  string
}

func (c *requestCapture) record(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.method, c.path, c.authz = r.Method, r.URL.Path, r.Header.Get("Authorization")
}

func (c *requestCapture) snapshot() (method, path, authz string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.method, c.path, c.authz
}

func TestListModelsRequestsPreparedPathWithBoundedReading(t *testing.T) {
	var captured requestCapture
	var (
		modeMu sync.Mutex
		mode   string
	)
	setMode := func(next string) {
		modeMu.Lock()
		mode = next
		modeMu.Unlock()
	}
	getMode := func() string {
		modeMu.Lock()
		defer modeMu.Unlock()
		return mode
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.record(r)
		switch getMode() {
		case "unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key sk-test-secret"}}`))
			return
		case "forbidden":
			w.WriteHeader(http.StatusForbidden)
			return
		case "unsupported":
			w.WriteHeader(http.StatusNotFound)
			return
		case "rate-limited":
			w.WriteHeader(http.StatusTooManyRequests)
			return
		case "server-error":
			w.WriteHeader(http.StatusInternalServerError)
			return
		case "oversize":
			_, _ = w.Write([]byte(`{"data":[{"id":"` + strings.Repeat("x", ModelsMaxResponseBytes) + `"}]}`))
			return
		case "corrupt":
			_, _ = w.Write([]byte(`{"data":[`))
			return
		case "slow":
			time.Sleep(1500 * time.Millisecond)
			return
		case "hang":
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "org/model-a"}, {"id": "model-b"}},
		})
	}))
	defer srv.Close()

	cfgStore := testConfigStore(2)
	pool := httpx.NewClientPool(cfgStore.Load(), httpx.WithTestOrigins(srv.URL, srv.URL))
	defer pool.Close()
	cli := NewClient(cfgStore, pool)

	models, err := cli.ListModels(context.Background(), ModelsRequestParams{
		APIURL: "https://api.example.com/relay/team/v1/responses",
		APIKey: "sk-test-secret",
	})
	if err != nil {
		t.Fatalf("ListModels error: %v", err)
	}
	gotMethod, gotPath, gotAuth := captured.snapshot()
	if gotMethod != http.MethodGet {
		t.Fatalf("method = %q, want GET", gotMethod)
	}
	if gotPath != "/relay/team/v1/models" {
		t.Fatalf("path = %q, want /relay/team/v1/models", gotPath)
	}
	if gotAuth != "Bearer sk-test-secret" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if len(models) != 2 || models[0] != "model-b" || models[1] != "org/model-a" {
		t.Fatalf("models = %v", models)
	}

	cases := []struct {
		mode       string
		wantStatus int
		wantCode   string
	}{
		{"unauthorized", http.StatusBadGateway, ModelsCodeUnauthorized},
		{"forbidden", http.StatusBadGateway, ModelsCodeUnauthorized},
		{"unsupported", http.StatusBadGateway, ModelsCodeUnsupported},
		{"rate-limited", http.StatusBadGateway, ModelsCodeRateLimited},
		{"server-error", http.StatusBadGateway, ModelsCodeUpstreamError},
		{"oversize", http.StatusBadGateway, ModelsCodeResponseTooLarge},
		{"corrupt", http.StatusBadGateway, ModelsCodeInvalidResponse},
		{"slow", http.StatusGatewayTimeout, ModelsCodeTimeout},
	}
	for _, tc := range cases {
		setMode(tc.mode)
		_, err := cli.ListModels(context.Background(), ModelsRequestParams{
			APIURL:         "https://api.example.com/v1",
			APIKey:         "sk-test-secret",
			TimeoutSeconds: 1,
		})
		var modelsErr *ModelsError
		if !errors.As(err, &modelsErr) {
			t.Fatalf("%s: err = %v, want *ModelsError", tc.mode, err)
		}
		if modelsErr.Status != tc.wantStatus || modelsErr.Code != tc.wantCode {
			t.Fatalf("%s: got %d %s, want %d %s", tc.mode, modelsErr.Status, modelsErr.Code, tc.wantStatus, tc.wantCode)
		}
		if strings.Contains(err.Error(), "sk-test-secret") {
			t.Fatalf("%s: secret leaked in %q", tc.mode, err.Error())
		}
		if modelsErr.Status == http.StatusUnauthorized {
			t.Fatalf("%s: upstream 401 must not surface as 401", tc.mode)
		}
	}

	// Cancellation propagates instead of being reported as an upstream failure.
	setMode("hang")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, err = cli.ListModels(ctx, ModelsRequestParams{APIURL: "https://api.example.com/v1", APIKey: "sk-test-secret"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: err = %v, want context.Canceled", err)
	}
}

func TestListModelsRejectsDangerousTargetWithoutRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	cfgStore := testConfigStore(2)
	pool := httpx.NewClientPool(cfgStore.Load(), httpx.WithTestOrigins(srv.URL, srv.URL))
	defer pool.Close()
	cli := NewClient(cfgStore, pool)

	_, err := cli.ListModels(context.Background(), ModelsRequestParams{
		APIURL: "http://127.0.0.1:9/v1",
		APIKey: "sk-test-secret",
	})
	var modelsErr *ModelsError
	if !errors.As(err, &modelsErr) || modelsErr.Code != ModelsCodeInvalidTarget {
		t.Fatalf("err = %v, want invalid_target", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("dangerous target received %d requests", hits.Load())
	}
}
