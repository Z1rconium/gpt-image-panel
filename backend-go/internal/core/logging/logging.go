package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
)

// ParseLevel maps Python LOG_LEVEL names to slog.Level.
func ParseLevel(levelName string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(levelName)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR", "CRITICAL":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// HourlyRotatingWriter writes log lines to <dir>/go-app-<pid>.log and rotates on local hour boundaries.
type HourlyRotatingWriter struct {
	mu             sync.Mutex
	dir            string
	filename       string
	retentionHours int
	nowFn          func() time.Time
	file           *os.File
	currentHour    string
	hourStartUnix  int64
	hourEndUnix    int64
	disabled       bool
}

// NewHourlyRotatingWriter creates a lazy-opening hourly rotating log writer and prunes expired logs.
func NewHourlyRotatingWriter(dir, baseName string, retentionHours int) *HourlyRotatingWriter {
	if retentionHours < 1 {
		retentionHours = 24
	}
	w := &HourlyRotatingWriter{
		dir:            dir,
		filename:       filepath.Join(dir, baseName),
		retentionHours: retentionHours,
		nowFn:          time.Now,
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.disabled = true
		return w
	}
	w.pruneExpired()
	return w
}

func (w *HourlyRotatingWriter) hourKey(t time.Time) string {
	return t.Local().Format("2006-01-02_15")
}

func (w *HourlyRotatingWriter) pruneExpired() {
	cutoff := w.nowFn().Add(-time.Duration(w.retentionHours) * time.Hour)
	matches, err := filepath.Glob(filepath.Join(w.dir, "*.log*"))
	if err != nil {
		return
	}
	for _, p := range matches {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(p)
		}
	}
}

func (w *HourlyRotatingWriter) ensureOpenLocked(now time.Time) error {
	if w.disabled {
		return nil
	}
	unixNow := now.Unix()
	if w.file != nil && unixNow >= w.hourStartUnix && unixNow < w.hourEndUnix {
		return nil
	}
	localNow := now.Local()
	hour := localNow.Format("2006-01-02_15")
	if w.file != nil && w.currentHour == hour {
		return nil
	}
	if w.file != nil {
		prevHour := w.currentHour
		_ = w.file.Close()
		w.file = nil
		w.hourStartUnix, w.hourEndUnix = 0, 0
		if prevHour != "" {
			rotated := fmt.Sprintf("%s.%s", w.filename, prevHour)
			_ = os.Rename(w.filename, rotated)
		}
		w.pruneExpired()
	}
	f, err := os.OpenFile(w.filename, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		w.disabled = true
		return err
	}
	w.file = f
	w.currentHour = hour
	start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), localNow.Hour(), 0, 0, 0, localNow.Location())
	next := start.Add(time.Hour)
	if start.Unix()+3600 == next.Unix() && next.Format("2006-01-02_15") != hour {
		w.hourStartUnix = start.Unix()
		w.hourEndUnix = next.Unix()
	} else {
		w.hourStartUnix, w.hourEndUnix = 0, 0
	}
	return nil
}

// Write implements io.Writer.
func (w *HourlyRotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.disabled {
		return len(p), nil
	}
	if err := w.ensureOpenLocked(w.nowFn()); err != nil || w.file == nil {
		return len(p), nil
	}
	return w.file.Write(p)
}

// Close closes the underlying log file if open.
func (w *HourlyRotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		w.hourStartUnix, w.hourEndUnix = 0, 0
		return err
	}
	return nil
}

// RedactingHandler wraps an slog.Handler and scrubs sensitive data from messages and attributes.
type RedactingHandler struct {
	next      slog.Handler
	secretsFn func() []string
}

// NewRedactingHandler creates a RedactingHandler delegating to next.
func NewRedactingHandler(next slog.Handler, secretsFn func() []string) *RedactingHandler {
	return &RedactingHandler{next: next, secretsFn: secretsFn}
}

func (h *RedactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *RedactingHandler) secrets() []string {
	if h.secretsFn == nil {
		return nil
	}
	return h.secretsFn()
}

func (h *RedactingHandler) redactAttr(attr slog.Attr, secrets []string) slog.Attr {
	switch attr.Value.Kind() {
	case slog.KindString:
		attr.Value = slog.StringValue(redaction.RedactSensitiveText(attr.Value.String(), secrets...))
	case slog.KindGroup:
		group := attr.Value.Group()
		out := make([]slog.Attr, len(group))
		for i, g := range group {
			out[i] = h.redactAttr(g, secrets)
		}
		attr.Value = slog.GroupValue(out...)
	case slog.KindAny:
		if err, ok := attr.Value.Any().(error); ok && err != nil {
			attr.Value = slog.StringValue(redaction.RedactSensitiveText(err.Error(), secrets...))
		}
	}
	return attr
}

func (h *RedactingHandler) Handle(ctx context.Context, r slog.Record) error {
	secrets := h.secrets()
	cloned := slog.NewRecord(r.Time, r.Level, redaction.RedactSensitiveText(r.Message, secrets...), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		cloned.AddAttrs(h.redactAttr(a, secrets))
		return true
	})
	return h.next.Handle(ctx, cloned)
}

func (h *RedactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	secrets := h.secrets()
	redacted := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		redacted[i] = h.redactAttr(a, secrets)
	}
	return &RedactingHandler{
		next:      h.next.WithAttrs(redacted),
		secretsFn: h.secretsFn,
	}
}

func (h *RedactingHandler) WithGroup(name string) slog.Handler {
	return &RedactingHandler{
		next:      h.next.WithGroup(name),
		secretsFn: h.secretsFn,
	}
}

// Setup configures structured redacted logging to stdout and an hourly rotating file.
func Setup(cfg *config.Config, secretsFn func() []string) (*slog.Logger, io.Closer) {
	level := ParseLevel(cfg.LogLevel)
	baseName := fmt.Sprintf("go-app-%d.log", os.Getpid())
	fileWriter := NewHourlyRotatingWriter(cfg.LogDir, baseName, cfg.LogRetentionHours)
	multi := io.MultiWriter(os.Stdout, fileWriter)
	baseHandler := slog.NewTextHandler(multi, &slog.HandlerOptions{Level: level})
	handler := NewRedactingHandler(baseHandler, secretsFn)
	logger := slog.New(handler)
	slog.SetDefault(logger)
	return logger, fileWriter
}
