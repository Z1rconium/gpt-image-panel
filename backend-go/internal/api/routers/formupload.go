package routers

import (
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
)

// P1-10 streaming form parsing helpers shared by the edit and assistant
// upload routes. Multipart bodies are consumed part-by-part through
// multipart.Reader so file parts are written exactly once into their
// destination, never spooled twice by ParseMultipartForm. Read deadlines are
// renewable per progress (idle) and size-dependent (total); writers without
// deadline support, such as httptest.ResponseRecorder, skip enforcement.

const (
	// maxFormValuePartBytes bounds one non-file part held in memory. The
	// largest legitimate value is a 32000-rune prompt (~128 KiB encoded), so
	// this leaves ample headroom while capping adversarial giant text fields.
	maxFormValuePartBytes = int64(1024 * 1024)
	// formTotalDeadlineBytesPerSecond grants one extra second of total read
	// budget per received MiB, so the size-dependent total deadline renews
	// while progress is made while still rejecting trickle uploads.
	formTotalDeadlineBytesPerSecond = int64(1024 * 1024)
)

// formReadDeadlines applies renewable read-idle and size-dependent total read
// deadlines while a form body is parsed (P1-10).
type formReadDeadlines struct {
	rc        *http.ResponseController
	idle      time.Duration
	totalBase time.Duration
	start     time.Time
	supported bool
}

func newFormReadDeadlines(w http.ResponseWriter, cfg *config.Config) *formReadDeadlines {
	idle := 15 * time.Second
	totalBase := 60 * time.Second
	if cfg != nil {
		if cfg.RequestBodyIdleTimeoutSeconds > 0 {
			idle = time.Duration(cfg.RequestBodyIdleTimeoutSeconds * float64(time.Second))
		}
		if cfg.RequestBodyTotalTimeoutSeconds > 0 {
			totalBase = time.Duration(cfg.RequestBodyTotalTimeoutSeconds * float64(time.Second))
		}
	}
	d := &formReadDeadlines{
		rc:        http.NewResponseController(w),
		idle:      idle,
		totalBase: totalBase,
		start:     time.Now(),
	}
	// Probe deadline support once: writers without it (httptest) disable
	// enforcement; reads stay bounded by the body-limit middleware and the
	// request context.
	d.supported = d.renew(0) == nil
	if d.supported {
		_ = d.rc.SetReadDeadline(time.Time{})
	}
	return d
}

// renew sets the read deadline: an idle window from now, bounded by a total
// deadline that grows with received bytes.
func (d *formReadDeadlines) renew(received int64) error {
	if !d.supported {
		return nil
	}
	now := time.Now()
	total := d.start.Add(d.totalBase + time.Duration(received/formTotalDeadlineBytesPerSecond)*time.Second)
	return d.rc.SetReadDeadline(minReadDeadline(now.Add(d.idle), total))
}

// clear removes the read deadline after the upload completes.
func (d *formReadDeadlines) clear() {
	if d.supported {
		_ = d.rc.SetReadDeadline(time.Time{})
	}
}

func minReadDeadline(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// deadlineProgressReader renews the read deadlines as bytes progress through
// the current part, tracking the received total for the size-dependent total
// deadline. The reader is reused across parts via reset.
type deadlineProgressReader struct {
	dl       *formReadDeadlines
	received int64
	r        io.Reader
}

func (p *deadlineProgressReader) reset(r io.Reader) {
	p.r = r
}

func (p *deadlineProgressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 {
		p.received += int64(n)
		_ = p.dl.renew(p.received)
	}
	return n, err
}

// streamMultipartForm consumes a multipart body part-by-part. Value parts are
// collected into the returned url.Values in arrival order, bounded per part;
// an over-bound value part is drained and reported through onValueTooLarge
// without aborting the parse. File parts for fields in fileFields are handed
// to visit with the deadline-progress reader; any other file part is drained
// and ignored, matching how ParseMultipartForm stored parts that handlers
// never read.
func streamMultipartForm(
	r *http.Request,
	mr *multipart.Reader,
	dl *formReadDeadlines,
	fileFields map[string]bool,
	onValueTooLarge func(),
	visit func(ctx context.Context, field, filename, contentType string, header textproto.MIMEHeader, body io.Reader) error,
) (url.Values, error) {
	vals := make(url.Values)
	reader := &deadlineProgressReader{dl: dl}

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		field := part.FormName()
		if field == "" {
			// Parts without a form name were skipped by ParseMultipartForm.
			reader.reset(part)
			_, _ = io.Copy(io.Discard, reader)
			continue
		}
		if part.FileName() == "" {
			reader.reset(part)
			data, readErr := io.ReadAll(io.LimitReader(reader, maxFormValuePartBytes+1))
			if readErr != nil {
				return nil, readErr
			}
			if int64(len(data)) > maxFormValuePartBytes {
				// Drain the remainder so later parts still parse; the
				// violation is reported by the handler after the parse.
				_, _ = io.Copy(io.Discard, reader)
				if onValueTooLarge != nil {
					onValueTooLarge()
				}
				continue
			}
			vals[field] = append(vals[field], string(data))
			continue
		}
		if !fileFields[field] {
			reader.reset(part)
			_, _ = io.Copy(io.Discard, reader)
			continue
		}
		reader.reset(part)
		if err := visit(r.Context(), field, part.FileName(), part.Header.Get("Content-Type"), part.Header, reader); err != nil {
			return nil, err
		}
	}
	return vals, nil
}

// formValuePreferred returns the first body value for key, falling back to the
// URL query, matching r.FormValue over a parsed multipart form (body values
// take precedence; query fills gaps).
func formValuePreferred(vals url.Values, r *http.Request, key string) string {
	if vs := vals[key]; len(vs) > 0 {
		return vs[0]
	}
	return r.URL.Query().Get(key)
}

// abortMultipartParse closes the request body when the parse loop abandons
// it mid-body: the server's post-handler drain of the unread remainder must
// fail fast (ErrBodyReadAfterClose) instead of blocking the pending response
// without a deadline. The JSON body limiter closes the body on its error
// paths for the same reason.
func abortMultipartParse(r *http.Request) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
}

// writeMultipartParseError maps a streaming parse abort onto the response
// contract: size violations -> 413, read timeouts -> 408, client cancel ->
// 400, everything else -> 400 malformed multipart. Staging admission errors
// are DomainErrors that keep their own status; body-level causes wrapped by
// the spooler (route-cap overflow, timeouts) are classified first because
// DomainError unwraps to its cause.
func writeMultipartParseError(w http.ResponseWriter, r *http.Request, cfgStore *config.Store, err error) {
	abortMultipartParse(r)
	switch {
	case errors.Is(err, middleware.ErrBodyTooLarge):
		middleware.WriteBodyLimitError(w, http.StatusRequestEntityTooLarge, "Request body too large")
		return
	case isReadTimeout(err):
		middleware.WriteBodyLimitError(w, http.StatusRequestTimeout, "Request body read timed out")
		return
	case errors.Is(err, context.Canceled):
		// The client is gone; the response is best-effort.
		writeRouteError(w, r, cfgStore, http.StatusBadRequest, "", "Invalid multipart form data", nil)
		return
	}
	var domErr *domainerr.DomainError
	if errors.As(err, &domErr) {
		writeServiceError(w, r, cfgStore, err)
		return
	}
	writeRouteError(w, r, cfgStore, http.StatusBadRequest, "", "Invalid multipart form data", nil)
}

func isReadTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr interface{ Timeout() bool }
	return errors.As(err, &netErr) && netErr.Timeout()
}
