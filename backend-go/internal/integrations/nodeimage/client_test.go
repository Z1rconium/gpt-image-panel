package nodeimage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestNodeImageClientUploadRetryAuthAndMarkdown(t *testing.T) {
	t.Parallel()

	tmp := filepath.Join(t.TempDir(), "my [shot] (1).png")
	if err := os.WriteFile(tmp, []byte("fakepng"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Header.Get("X-API-Key") == "bad" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.ReadAll(r.Body)
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"upstream flake"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"links":{"direct":"https://cdn.nodeimage.com/i/test photo.png"}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, srv.Client())

	res, err := client.UploadImageFile(context.Background(), tmp, "my [shot] (1).png", EffectiveSettings{
		Enabled: true,
		APIKey:  "good-key",
	})
	if err != nil {
		t.Fatalf("UploadImageFile: %v", err)
	}
	if res.URL != "https://cdn.nodeimage.com/i/test photo.png" {
		t.Fatalf("unexpected url: %q", res.URL)
	}
	wantMD := `![my \[shot\] \(1\).png](https://cdn.nodeimage.com/i/test%20photo.png)`
	if res.Markdown != wantMD {
		t.Fatalf("markdown=%q want %q", res.Markdown, wantMD)
	}

	_, err = client.UploadImageFile(context.Background(), tmp, "ok.png", EffectiveSettings{
		Enabled: true,
		APIKey:  "bad",
	})
	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("expected AuthError, got %v", err)
	}
}
