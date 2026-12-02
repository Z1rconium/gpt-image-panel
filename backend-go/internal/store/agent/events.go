package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// PendingTurnEvent holds an unpersisted event (type + payload map).
type PendingTurnEvent struct {
	Type string
	Data map[string]any
}

// ReadEventCursor returns the highest persisted seq in agent_turn_events for turnID (or 0 if none).
func (s *Store) ReadEventCursor(ctx context.Context, turnID string) (int64, error) {
	var cur int64
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM agent_turn_events WHERE turn_id = ?`, turnID).Scan(&cur)
	}, db.WithMetricName("agent_read_event_cursor"))
	return cur, err
}

// AppendTurnEvents writes a contiguous batch of events starting at startSeq under optional lease owner fencing.
func (s *Store) AppendTurnEvents(ctx context.Context, turnID string, events []PendingTurnEvent, startSeq int64, owner *string) (int64, error) {
	if len(events) == 0 {
		return startSeq - 1, nil
	}
	nowStr := utils.UTCNow(s.now())
	lastSeq := startSeq + int64(len(events)) - 1
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireOwnerOnConn(ctx, conn, owner, turnID, "", "", s.now()); err != nil {
			return err
		}
		stmt, err := conn.PrepareContext(ctx, `INSERT INTO agent_turn_events (turn_id, seq, type, data_json, created_at) VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for offset, ev := range events {
			dataMap := ev.Data
			if dataMap == nil {
				dataMap = map[string]any{}
			}
			b, merr := utils.MarshalNoEscapeHTML(dataMap)
			if merr != nil {
				return merr
			}
			if _, eerr := stmt.ExecContext(ctx, turnID, startSeq+int64(offset), ev.Type, string(b), nowStr); eerr != nil {
				return eerr
			}
		}
		return nil
	}, db.WithMetricName("agent_append_turn_events"))
	return lastSeq, err
}

// AppendTurnEvent appends one event computing MAX(seq)+1 in the transaction.
func (s *Store) AppendTurnEvent(ctx context.Context, turnID, eventType string, data map[string]any) (int64, error) {
	if data == nil {
		data = map[string]any{}
	}
	b, err := utils.MarshalNoEscapeHTML(data)
	if err != nil {
		return 0, err
	}
	nowStr := utils.UTCNow(s.now())
	var seq int64
	err = s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var maxSeq int64
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM agent_turn_events WHERE turn_id = ?`, turnID).Scan(&maxSeq); err != nil {
			return err
		}
		seq = maxSeq + 1
		_, err := conn.ExecContext(
			ctx,
			`INSERT INTO agent_turn_events (turn_id, seq, type, data_json, created_at) VALUES (?, ?, ?, ?, ?)`,
			turnID, seq, eventType, string(b), nowStr,
		)
		return err
	}, db.WithMetricName("agent_append_turn_event"))
	return seq, err
}

// ListTurnEvents returns events with seq > afterSeq ordered ascending up to limit.
func (s *Store) ListTurnEvents(ctx context.Context, turnID string, afterSeq int64, limit int) ([]TurnEventRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	out := []TurnEventRecord{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT seq, type, data_json FROM agent_turn_events WHERE turn_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`,
			turnID, afterSeq, max(1, limit),
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var rec TurnEventRecord
			var dataJSON string
			if err := rows.Scan(&rec.Seq, &rec.Type, &dataJSON); err != nil {
				return err
			}
			rec.Data = map[string]any{}
			if strings.TrimSpace(dataJSON) != "" {
				var parsed map[string]any
				if json.Unmarshal([]byte(dataJSON), &parsed) == nil && parsed != nil {
					rec.Data = parsed
				}
			}
			out = append(out, rec)
		}
		return rows.Err()
	}, db.WithMetricName("agent_list_turn_events"))
	return out, err
}

// PurgeTurnEvents deletes events for turns that finished older than retentionSeconds ago.
func (s *Store) PurgeTurnEvents(ctx context.Context, retentionSeconds int) (int64, error) {
	if retentionSeconds < 1 {
		retentionSeconds = 1
	}
	cutoff := utils.UTCNow(s.now().Add(-time.Duration(retentionSeconds) * time.Second))
	var affected int64
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`DELETE FROM agent_turn_events
			 WHERE turn_id IN (SELECT id FROM agent_turns WHERE finished_at IS NOT NULL AND finished_at < ?)`,
			cutoff,
		)
		if err != nil {
			return err
		}
		affected, _ = res.RowsAffected()
		return nil
	}, db.WithMetricName("agent_purge_events"))
	return affected, err
}
