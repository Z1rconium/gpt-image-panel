package llmclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
)

type byteLimitReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
	label     string
}

func (b *byteLimitReader) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			b.exceeded = true
			return 0, fmt.Errorf("%s response stream exceeded byte limit", b.label)
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}

// IdleTimeoutReader wraps a response body so a read stall longer than idle
// cancels the request context (unblocking the read) without a watcher
// goroutine: each Read arms a one-shot timer that fires cancel on the runtime
// timer goroutine and disarms on return.
type IdleTimeoutReader struct {
	r       io.Reader
	cancel  context.CancelFunc
	idle    time.Duration
	expired atomic.Bool
}

// WrapIdleTimeout wraps body with a per-read stall limit of idle. cancel must
// cancel the request context the body reads are bound to. idle <= 0 keeps the
// body unguarded.
func WrapIdleTimeout(body io.Reader, cancel context.CancelFunc, idle time.Duration) *IdleTimeoutReader {
	return &IdleTimeoutReader{r: body, cancel: cancel, idle: idle}
}

// Expired reports whether the idle deadline fired since the last successful read.
func (i *IdleTimeoutReader) Expired() bool {
	return i.expired.Load()
}

func (i *IdleTimeoutReader) Read(p []byte) (int, error) {
	if i.idle <= 0 || i.r == nil {
		if i.r == nil {
			return 0, io.EOF
		}
		return i.r.Read(p)
	}
	t := time.AfterFunc(i.idle, func() {
		i.expired.Store(true)
		if i.cancel != nil {
			i.cancel()
		}
	})
	n, err := i.r.Read(p)
	t.Stop()
	return n, err
}

// sseScannerPool recycles the 64KB scanner buffers allocated per SSE stream
// (upstream/transport.go's sseReaderPool is the precedent).
var sseScannerPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 64*1024)
		return &buf
	},
}

// StreamSSE incrementally reads bounded SSE JSON frames and invokes onEvent per parsed JSON object.
func StreamSSE(
	reqCtx context.Context,
	body io.Reader,
	maxRespBytes int64,
	maxFrameBytes int64,
	label string,
	secret string,
	onEvent func(map[string]any) error,
) error {
	if strings.TrimSpace(label) == "" {
		label = "LLM"
	}
	lr := &byteLimitReader{r: body, remaining: maxRespBytes, label: label}
	scanner := bufio.NewScanner(lr)
	bufPtr := sseScannerPool.Get().(*[]byte)
	scanner.Buffer((*bufPtr)[:0], int(max(64*1024, maxFrameBytes)))
	defer sseScannerPool.Put(bufPtr)

	var dataLines []string
	flushFrame := func() (stop bool, err error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payloadStr := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payloadStr == "" {
			return false, nil
		}
		if payloadStr == "[DONE]" {
			return true, nil
		}
		var evObj map[string]any
		if uErr := json.Unmarshal([]byte(payloadStr), &evObj); uErr != nil || evObj == nil {
			// Agent tool execution depends on a trustworthy terminal frame. Silently
			// skipping malformed data could hide contradictory status or tool payloads.
			return false, fmt.Errorf("%s stream returned malformed JSON", label)
		}
		if err := onEvent(evObj); err != nil {
			return false, err
		}
		return false, nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			stop, ferr := flushFrame()
			if ferr != nil {
				return ferr
			}
			if stop {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
	if serr := scanner.Err(); serr != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(serr) {
			return &TimeoutError{Message: label + " stream timed out", Err: serr}
		}
		if lr.exceeded {
			return &Error{Status: http.StatusBadGateway, Message: serr.Error(), Err: serr}
		}
		return &Error{
			Status:  http.StatusBadGateway,
			Message: redaction.RedactSensitiveText(label+" response stream error: "+serr.Error(), secret),
			Err:     serr,
		}
	}
	_, ferr := flushFrame()
	return ferr
}
