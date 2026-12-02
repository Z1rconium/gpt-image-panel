package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPythonHealthcheckShimSuccessAndDeprecationWarning(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	script := "import urllib.request; urllib.request.urlopen('http://localhost:" + u.Port() + "/health')"
	var stderr bytes.Buffer
	code := run([]string{"-c", script}, func(string) string { return "" }, &stderr, srv.Client())
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr=%s)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "DEPRECATION:") {
		t.Fatalf("expected deprecation warning on stderr, got %q", stderr.String())
	}
}

func TestPythonHealthcheckShimNon200ReturnsOne(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	script := `import urllib.request; urllib.request.urlopen("http://127.0.0.1:` + u.Port() + `/health")`
	var stderr bytes.Buffer
	code := run([]string{"-c", script}, func(string) string { return "" }, &stderr, srv.Client())
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}

func TestPythonHealthcheckShimRejectsArbitraryCommandsAndNonLoopback(t *testing.T) {
	t.Parallel()

	cases := [][]string{
		{"-m", "pytest"},
		{"script.py"},
		{"-c", "print('hello')"},
		{"-c", "import urllib.request; urllib.request.urlopen('http://example.com:9090/health')"},
		{"-c", "import urllib.request; urllib.request.urlopen('http://localhost:9090/api/settings')"},
	}
	for _, args := range cases {
		var stderr bytes.Buffer
		code := run(args, func(string) string { return "" }, &stderr, nil)
		if code != 2 {
			t.Fatalf("args %v exit code = %d, want 2 (stderr=%s)", args, code, stderr.String())
		}
	}
}
