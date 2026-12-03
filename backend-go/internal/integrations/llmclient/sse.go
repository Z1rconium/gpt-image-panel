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
	scanner.Buffer(make([]byte, 64*1024), int(max(64*1024, maxFrameBytes)))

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
			return false, nil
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
