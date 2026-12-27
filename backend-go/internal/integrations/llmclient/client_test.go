package llmclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

func TestPostJSONRedactsErrorsAndTimeouts(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "auth":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key sk-secret-123"}}`))
		case "slow":
			time.Sleep(1500 * time.Millisecond)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"gpt-4o","ok":true}`))
		}
	}))
	defer srv.Close()

	cfg, _ := config.Load(os.LookupEnv)
	pool := httpx.NewClientPool(cfg, httpx.WithTestOrigins(srv.URL, srv.URL))
	defer pool.Close()
	cli := NewClient(config.NewStore(cfg), pool)

	target, err := pool.PrepareUpstreamURL(context.Background(), "https://api.example.com/v1/chat/completions", false)
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := cli.PostJSON(context.Background(), JSONRequestParams{
		TargetURL: target,
		APIKey:    "sk-secret-123",
		Body:      []byte(`{}`),
		Label:     "TestLLM",
	})
	if err != nil || res["ok"] != true {
		t.Fatalf("PostJSON=(%+v,%v)", res, err)
	}

	mode = "auth"
	_, _, err = cli.PostJSON(context.Background(), JSONRequestParams{
		TargetURL: target,
		APIKey:    "sk-secret-123",
		Body:      []byte(`{}`),
		Label:     "TestLLM",
	})
	var upErr *Error
	if !errors.As(err, &upErr) || upErr.Status != http.StatusUnauthorized || strings.Contains(upErr.Message, "sk-secret-123") {
		t.Fatalf("expected redacted 401 Error, got %v", err)
	}

	mode = "slow"
	_, _, err = cli.PostJSON(context.Background(), JSONRequestParams{
		TargetURL:      target,
		APIKey:         "sk-secret-123",
		Body:           []byte(`{}`),
		TimeoutSeconds: 1,
		Label:          "TestLLM",
	})
	var toErr *TimeoutError
	if !errors.As(err, &toErr) {
		t.Fatalf("expected TimeoutError, got %v", err)
	}
}

func TestStreamSSEParsesEventsAndStopsOnDone(t *testing.T) {
	sse := "data: {\"a\":1}\n\n: keepalive\n\ndata: {\"b\":2}\n\ndata: [DONE]\n\ndata: {\"c\":3}\n\n"
	var got []map[string]any
	err := StreamSSE(context.Background(), strings.NewReader(sse), 1024, 512, "Agent", "", func(ev map[string]any) error {
		got = append(got, ev)
		return nil
	})
	if err != nil || len(got) != 2 || got[0]["a"] != float64(1) || got[1]["b"] != float64(2) {
		t.Fatalf("unexpected StreamSSE output: got=%+v err=%v", got, err)
	}

	err = StreamSSE(context.Background(), strings.NewReader("data: {not-json}\n\n"), 1024, 512, "Agent", "", func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "malformed JSON") {
		t.Fatalf("expected malformed JSON to fail closed, got %v", err)
	}

	// Exceeding byte limit surfaces *Error
	big := fmt.Sprintf("data: {\"x\":%q}\n\n", strings.Repeat("z", 200))
	err = StreamSSE(context.Background(), strings.NewReader(big), 50, 512, "Agent", "", func(map[string]any) error { return nil })
	var upErr *Error
	if !errors.As(err, &upErr) {
		t.Fatalf("expected byte limit Error, got %v", err)
	}
}

func TestWrapIdleTimeoutCancelsStalledRead(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	release := make(chan struct{})
	body := io.Reader(func() io.Reader {
		return aReaderFunc(func(p []byte) (int, error) {
			<-release
			return 0, io.EOF
		})
	}())
	idle := WrapIdleTimeout(body, cancel, 20*time.Millisecond)

	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 4)
		_, err := idle.Read(buf)
		done <- err
	}()

	select {
	case <-ctx.Done():
		// idle deadline fired and cancelled the request context while the
		// underlying read was still blocked
		if !idle.Expired() {
			t.Fatal("expected idle reader to report expiry")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected stalled read to be cancelled by the idle deadline")
	}
	close(release)
	<-done
}

type aReaderFunc func([]byte) (int, error)

func (f aReaderFunc) Read(p []byte) (int, error) { return f(p) }
