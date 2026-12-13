package imagejobs

import (
	"context"
	"net/http"
	"time"

	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

const sseIdleCheckInterval = time.Second

func setSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

func writeSSEBytes(fw *ssefeed.FrameWriter, conn *ssefeed.Connection, b []byte) error {
	if err := fw.WriteFrame(b); err != nil {
		return err
	}
	conn.MarkSent()
	return nil
}

// StreamGenerateJobs serves GET /api/generate/jobs/events until disconnect.
func (s *Service) StreamGenerateJobs(ctx context.Context, clientIP string, w http.ResponseWriter) error {
	conn, err := ssefeed.OpenConnection(ctx, s.sseLimiter, clientIP)
	if err != nil {
		return err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn.Close(cleanCtx)
	}()

	_, listFeed := s.ensureSSEFeeds()
	subCh, unsub := listFeed.Subscribe(ctx, "all")
	defer unsub()

	initialJobs, err := s.ReconcileActiveJobs(ctx)
	if err != nil {
		return err
	}

	setSSEHeaders(w)
	fw := ssefeed.NewFrameWriter(w)
	initialPayload, err := ssefeed.EncodeEventPayload(initialJobs)
	if err != nil {
		return err
	}
	lastDigest := ssefeed.PayloadDigest(initialPayload)
	frame, err := ssefeed.SerializeSSEEventWithPayload("jobs", initialJobs, initialPayload, nil)
	if err != nil {
		return err
	}
	if err := writeSSEBytes(fw, conn, frame); err != nil {
		return nil
	}

	for {
		waitDur := conn.WaitTimeout(sseIdleCheckInterval)
		timer := time.NewTimer(waitDur)
		var ev ssefeed.Event
		got := false
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case ev = <-subCh:
			timer.Stop()
			got = true
		case <-timer.C:
		}

		if got {
			// Activity path: renew the slot by absolute deadline even when
			// frames keep flowing and the idle heartbeat never fires.
			if !conn.EnsureLease(ctx) {
				return nil
			}
			if ev.Missing {
				continue
			}
			switch ev.Event {
			case "job":
				if _, ok := ev.Data.(generation.GenerateJobStatus); ok {
					b, serr := ssefeed.SerializeEventFrame(ev)
					if serr != nil {
						return serr
					}
					if err := writeSSEBytes(fw, conn, b); err != nil {
						return nil
					}
				}
			case "jobs":
				if jobs, ok := ev.Data.([]generation.GenerateJobStatus); !ok || jobs == nil {
					ev.Data = []generation.GenerateJobStatus{}
					ev.Payload = nil
				}
				digest, derr := ev.FrameDigest()
				if derr != nil {
					return derr
				}
				if digest == lastDigest {
					continue
				}
				lastDigest = digest
				b, serr := ssefeed.SerializeEventFrame(ev)
				if serr != nil {
					return serr
				}
				if err := writeSSEBytes(fw, conn, b); err != nil {
					return nil
				}
			}
			continue
		}

		switch conn.Heartbeat(ctx) {
		case "stop":
			return nil
		case "keepalive":
			if err := writeSSEBytes(fw, conn, []byte(ssefeed.KeepAliveFrame)); err != nil {
				return nil
			}
		}
	}
}

// StreamGenerateJob serves GET /api/generate/{job_id}/events until terminal state or disconnect.
func (s *Service) StreamGenerateJob(ctx context.Context, jobID, clientIP string, w http.ResponseWriter) error {
	initial, err := s.ResolveGenerateJobView(ctx, jobID)
	if err != nil {
		return err
	}
	if initial == nil {
		return &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Generation job not found"}
	}

	conn, err := ssefeed.OpenConnection(ctx, s.sseLimiter, clientIP)
	if err != nil {
		return err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn.Close(cleanCtx)
	}()

	jobFeed, _ := s.ensureSSEFeeds()
	subCh, unsub := jobFeed.Subscribe(ctx, jobID)
	defer unsub()

	current, err := s.ResolveGenerateJobView(ctx, jobID)
	if err != nil {
		return err
	}
	if current == nil {
		return &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Generation job not found"}
	}

	setSSEHeaders(w)
	fw := ssefeed.NewFrameWriter(w)
	initialPayload, err := ssefeed.EncodeEventPayload(current)
	if err != nil {
		return err
	}
	lastDigest := ssefeed.PayloadDigest(initialPayload)
	frame, err := ssefeed.SerializeSSEEventWithPayload("job", current, initialPayload, nil)
	if err != nil {
		return err
	}
	if err := writeSSEBytes(fw, conn, frame); err != nil {
		return nil
	}
	if !ijstore.ActiveStatuses[current.Status] {
		return nil
	}

	for _, cached := range s.GetCachedPreviews(jobID) {
		pFrame, perr := ssefeed.SerializeSSEEvent("preview", cached, nil)
		if perr == nil {
			if err := writeSSEBytes(fw, conn, pFrame); err != nil {
				return nil
			}
		}
	}

	for {
		waitDur := conn.WaitTimeout(sseIdleCheckInterval)
		timer := time.NewTimer(waitDur)
		var ev ssefeed.Event
		got := false
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case ev = <-subCh:
			timer.Stop()
			got = true
		case <-timer.C:
		}

		if got {
			// Activity path: renew the slot by absolute deadline even when
			// frames keep flowing and the idle heartbeat never fires.
			if !conn.EnsureLease(ctx) {
				return nil
			}
			if ev.Missing {
				return nil
			}
			switch ev.Event {
			case "preview":
				if _, ok := ev.Data.(PreviewFrame); ok {
					b, perr := ssefeed.SerializeEventFrame(ev)
					if perr == nil {
						if err := writeSSEBytes(fw, conn, b); err != nil {
							return nil
						}
					}
				}
			case "job":
				job, ok := ev.Data.(generation.GenerateJobStatus)
				if !ok {
					continue
				}
				digest, derr := ev.FrameDigest()
				if derr != nil {
					return derr
				}
				if digest == lastDigest {
					continue
				}
				lastDigest = digest
				b, jerr := ssefeed.SerializeEventFrame(ev)
				if jerr != nil {
					return jerr
				}
				if err := writeSSEBytes(fw, conn, b); err != nil {
					return nil
				}
				if !ijstore.ActiveStatuses[job.Status] {
					return nil
				}
			}
			continue
		}

		switch conn.Heartbeat(ctx) {
		case "stop":
			return nil
		case "keepalive":
			if err := writeSSEBytes(fw, conn, []byte(ssefeed.KeepAliveFrame)); err != nil {
				return nil
			}
		}
	}
}
