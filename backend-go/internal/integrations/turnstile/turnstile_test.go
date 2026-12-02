package turnstile

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func TestTurnstileVerifyToken(t *testing.T) {
	t.Parallel()

	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotForm, _ = url.ParseQuery(string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	cfg := &config.Config{
		TurnstileEnabled:        true,
		TurnstileSiteKey:        "site-1",
		TurnstileSecretKey:      "secret-1",
		TurnstileVerifyURL:      srv.URL,
		TurnstileTimeoutSeconds: 5,
	}
	if !Active(cfg) {
		t.Fatal("expected Active=true")
	}

	client := NewClient(srv.Client())
	res := client.VerifyToken(context.Background(), cfg, "tok-123", "203.0.113.5")
	if !res.OK {
		t.Fatalf("expected OK=true, got %+v", res)
	}
	if gotForm.Get("secret") != "secret-1" || gotForm.Get("response") != "tok-123" || gotForm.Get("remoteip") != "203.0.113.5" {
		t.Fatalf("unexpected form sent: %v", gotForm)
	}

	// HTTP 500 fails closed
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	cfg.TurnstileVerifyURL = errSrv.URL
	res = client.VerifyToken(context.Background(), cfg, "tok-123", "203.0.113.5")
	if res.OK || len(res.ErrorCodes) == 0 {
		t.Fatalf("expected failed verification on HTTP 500, got %+v", res)
	}
}
