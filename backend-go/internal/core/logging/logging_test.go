package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRedactingHandlerScrubsMessageAndAttrs(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	base := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	h := NewRedactingHandler(base, func() []string { return []string{"top-secret-key-999"} })
	logger := slog.New(h)

	logger.Info("request failed with top-secret-key-999 and https://u:p@api.example.com/v1?token=abc",
		slog.String("header", "Bearer tok-12345"),
		slog.Any("err", errors.New("api_key=rawval99")),
		slog.Group("nested", slog.String("proxy", "socks5://user:pass@127.0.0.1:1080")),
	)

	out := buf.String()
	for _, leaked := range []string{"top-secret-key-999", "u:p", "token=abc", "tok-12345", "rawval99", "user:pass"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("log output leaked %q: %s", leaked, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in output: %s", out)
	}
}

func TestHourlyRotatingWriterRotatesAndPrunes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stale := filepath.Join(dir, "old.log.2020-01-01_00")
	if err := os.WriteFile(stale, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	curTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	w := NewHourlyRotatingWriter(dir, "go-app.log", 24)
	w.nowFn = func() time.Time { return curTime }
	defer w.Close()

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("expected stale log file pruned, err=%v", err)
	}

	if _, err := w.Write([]byte("hour 10\n")); err != nil {
		t.Fatalf("write hour 10: %v", err)
	}
	curTime = curTime.Add(time.Hour)
	if _, err := w.Write([]byte("hour 11\n")); err != nil {
		t.Fatalf("write hour 11: %v", err)
	}

	prevHourName := "go-app.log." + time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Local().Format("2006-01-02_15")
	gotRotated, err := os.ReadFile(filepath.Join(dir, prevHourName))
	if err != nil {
		t.Fatalf("read rotated file %s: %v", prevHourName, err)
	}
	if string(gotRotated) != "hour 10\n" {
		t.Fatalf("rotated content=%q want %q", string(gotRotated), "hour 10\n")
	}

	gotCur, err := os.ReadFile(filepath.Join(dir, "go-app.log"))
	if err != nil {
		t.Fatalf("read current file: %v", err)
	}
	if string(gotCur) != "hour 11\n" {
		t.Fatalf("current content=%q want %q", string(gotCur), "hour 11\n")
	}
}
