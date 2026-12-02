package sseproxy

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSSEReverseProxyStreamingAndDisconnect(t *testing.T) {
	upstreamStarted := make(chan struct{})
	upstreamDisconnected := make(chan struct{})
	sendNextFrame := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("upstream response writer does not implement http.Flusher")
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, ": keep-alive\n\n")
		flusher.Flush()
		close(upstreamStarted)

		select {
		case <-sendNextFrame:
			_, _ = io.WriteString(w, "id: 1\nevent: progress\ndata: {\"stage\":\"running\"}\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			close(upstreamDisconnected)
			return
		}

		<-r.Context().Done()
		close(upstreamDisconnected)
	}))
	defer upstream.Close()

	targetURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	proxy.FlushInterval = -1

	proxyServer := httptest.NewServer(proxy)
	defer proxyServer.Close()

	goroutinesBefore := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyServer.URL+"/api/generate/job-1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("expected text/event-stream Content-Type, got %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("expected Cache-Control private, no-store, got %q", got)
	}
	if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("expected X-Accel-Buffering no, got %q", got)
	}

	<-upstreamStarted
	reader := bufio.NewReader(resp.Body)

	// 1. Verify keep-alive frame arrives immediately without waiting for stream close.
	startKeepalive := time.Now()
	line1, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading keep-alive line: %v", err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading keep-alive blank line: %v", err)
	}
	if line1 != ": keep-alive\n" || line2 != "\n" {
		t.Fatalf("unexpected keep-alive frame: %q %q", line1, line2)
	}
	if elapsed := time.Since(startKeepalive); elapsed > 100*time.Millisecond {
		t.Fatalf("keep-alive took too long (buffered?): %v", elapsed)
	}

	// 2. Verify named SSE event flushes immediately.
	startEvent := time.Now()
	close(sendNextFrame)
	var frameLines []string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading SSE event: %v", err)
		}
		frameLines = append(frameLines, line)
		if line == "\n" {
			break
		}
	}
	frame := strings.Join(frameLines, "")
	if frame != "id: 1\nevent: progress\ndata: {\"stage\":\"running\"}\n\n" {
		t.Fatalf("unexpected SSE event frame: %q", frame)
	}
	if elapsed := time.Since(startEvent); elapsed > 100*time.Millisecond {
		t.Fatalf("SSE event took too long (buffered?): %v", elapsed)
	}

	// 3. Cancel client context and verify upstream cancellation propagates promptly.
	cancelStart := time.Now()
	cancel()
	select {
	case <-upstreamDisconnected:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("upstream handler did not receive disconnect cancellation within 500ms")
	}
	if elapsed := time.Since(cancelStart); elapsed > 200*time.Millisecond {
		t.Logf("disconnect propagation took %v", elapsed)
	}

	_ = resp.Body.Close()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= goroutinesBefore+2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}
