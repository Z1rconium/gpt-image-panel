package agent

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"time"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
)

const (
	MaxStreamCursor = int64(math.MaxInt64)
	EventBatchLimit = 200
)

func terminalEventFor(turn *agentstore.TurnRecord) (string, map[string]any) {
	switch turn.Status {
	case "completed":
		return "turn.completed", map[string]any{"rounds_used": turn.RoundsUsed}
	case "cancelled":
		return "turn.cancelled", map[string]any{}
	default:
		msg := "The Agent turn failed."
		if turn.ErrorMessage != nil && *turn.ErrorMessage != "" {
			msg = *turn.ErrorMessage
		}
		return "turn.failed", map[string]any{"message": msg}
	}
}

// StreamTurnEvents streams replayable Agent turn SSE events with idle-only TTL enforcement.
func (s *Service) StreamTurnEvents(ctx context.Context, turnID string, after int64, clientIP string, w http.ResponseWriter) error {
	turn, err := s.store.GetTurn(ctx, turnID)
	if err != nil {
		return err
	}
	if turn == nil {
		return &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Agent turn not found"}
	}

	conn, err := ssefeed.OpenConnection(ctx, s.sseLimit, clientIP, ssefeed.WithIdleTTLOnly(true))
	if err != nil {
		return err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn.Close(cleanCtx)
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	writeFrame := func(frame []byte, countSent bool) error {
		if _, werr := w.Write(frame); werr != nil {
			return werr
		}
		if ferr := rc.Flush(); ferr != nil {
			return ferr
		}
		if countSent {
			conn.MarkSent()
		}
		return nil
	}

	wakeupCh, unsub := s.subscribeWakeup(turnID)
	defer unsub()
	if s.crossWorkerTurnStream() {
		unsubPoller := s.subscribeTurnPoller(turnID)
		defer unsubPoller()
	}

	cursor := max(int64(0), after)

	for {
		if conn.HeartbeatWithIdle(ctx, false) == "stop" {
			return nil
		}
		events, err := s.store.ListTurnEvents(ctx, turnID, cursor, EventBatchLimit)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("Agent event stream query failed", slog.String("turn_id", turnID), slog.String("error", err.Error()))
			}
			return nil
		}
		for _, ev := range events {
			cursor = ev.Seq
			eid := ev.Seq
			frame, ferr := ssefeed.SerializeSSEEvent(ev.Type, ev.Data, &eid)
			if ferr != nil {
				return nil
			}
			if werr := writeFrame(frame, true); werr != nil {
				return nil
			}
			if TerminalEventTypes[ev.Type] {
				return nil
			}
		}
		if len(events) > 0 {
			continue
		}

		curTurn, err := s.store.GetTurn(ctx, turnID)
		if err != nil || curTurn == nil {
			return nil
		}
		if agentstore.TerminalTurnStatuses[curTurn.Status] {
			evType, data := terminalEventFor(curTurn)
			nextID := cursor
			if nextID < MaxStreamCursor {
				nextID++
			}
			frame, ferr := ssefeed.SerializeSSEEvent(evType, data, &nextID)
			if ferr == nil {
				_ = writeFrame(frame, true)
			}
			return nil
		}

		idleAction := conn.CheckIdle()
		if idleAction == "stop" {
			return nil
		}
		if idleAction == "keepalive" {
			if werr := writeFrame([]byte(ssefeed.KeepAliveFrame), false); werr != nil {
				return nil
			}
		}

		// Event delivery is wakeup-driven: in-process notifications in
		// single-instance bus mode, the coalesced per-turn DB poller when
		// cross-worker visibility is needed. This tick is only the
		// keep-alive/TTL safety bound.
		pollTick := conn.WaitTimeout(5 * time.Second)
		timer := time.NewTimer(pollTick)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-wakeupCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// RunStaleTurnSweeper owns the StaleSweepTick maintenance loop at process
// level: every connected stream used to run its own SweepStaleTurns every
// 30s, multiplying one maintenance query by the stream count (P2-2). The
// sweep keeps its cross-instance lease semantics inside the store.
func (s *Service) RunStaleTurnSweeper(ctx context.Context) error {
	ticker := time.NewTicker(StaleSweepTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := s.store.PurgeExpiredAdmissions(ctx); err != nil && ctx.Err() == nil && s.logger != nil {
				s.logger.Warn("Agent admission cleanup failed", slog.String("error", err.Error()))
			}
			if _, err := s.store.SweepStaleTurns(ctx); err != nil {
				s.metricsCount("agent.stale_sweep_failed", 1)
				if s.logger != nil {
					s.logger.Debug("Agent stale turn sweep failed", slog.String("error", err.Error()))
				}
				continue
			}
			s.metricsCount("agent.stale_sweeps", 1)
		}
	}
}

func (s *Service) metricsCount(name string, n int64) {
	if s.metricsStore != nil {
		s.metricsStore.Increment(name, n)
	}
}

// crossWorkerTurnStream reports whether turn streams must poll the shared DB
// for events written by other workers (multi-instance, or single-instance
// with the in-process SSE bus disabled).
func (s *Service) crossWorkerTurnStream() bool {
	if s.topology == nil || !s.topology.IsSingleInstance() {
		return true
	}
	cfg := s.config()
	return cfg != nil && !cfg.GoSSEInProcessBus
}
