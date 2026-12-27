package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func attachAssetRefBlocksOnConn(ctx context.Context, conn *sql.Conn, messages []agentschema.AgentMessage) ([]agentschema.AgentMessage, error) {
	var userIDs []string
	for _, m := range messages {
		if m.Role == "user" {
			userIDs = append(userIDs, m.ID)
		}
	}
	type msgBlocks struct {
		order []string
		byRef map[string]map[string]any
	}
	groups := make(map[string]*msgBlocks)
	if len(userIDs) > 0 {
		ph := strings.Repeat("?,", len(userIDs)-1) + "?"
		args := make([]any, len(userIDs))
		for i, id := range userIDs {
			args[i] = id
		}
		rows, err := conn.QueryContext(
			ctx,
			`SELECT r.id AS ref_id, r.message_id, r.alias, r.collection_id, i.ref_label, a.explicit
			 FROM agent_message_asset_refs r
			 LEFT JOIN agent_message_asset_ref_images a ON a.asset_ref_id = r.id
			 LEFT JOIN agent_message_images i ON i.id = a.input_image_row_id
			 WHERE r.message_id IN (`+ph+`)
			 ORDER BY r.message_id, r.position, a.position`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var refID, msgID, alias string
			var colID, refLabel sql.NullString
			var explicit sql.NullInt64
			if err := rows.Scan(&refID, &msgID, &alias, &colID, &refLabel, &explicit); err != nil {
				return nil, err
			}
			mg := groups[msgID]
			if mg == nil {
				mg = &msgBlocks{byRef: make(map[string]map[string]any)}
				groups[msgID] = mg
			}
			blk := mg.byRef[refID]
			if blk == nil {
				var colVal any
				if colID.Valid {
					colVal = colID.String
				}
				blk = map[string]any{
					"id":            refID,
					"type":          "asset_refs",
					"alias":         alias,
					"collection_id": colVal,
					"refs":          []string{},
					"explicit_refs": []string{},
				}
				mg.byRef[refID] = blk
				mg.order = append(mg.order, refID)
			}
			if refLabel.Valid {
				refs := blk["refs"].([]string)
				blk["refs"] = append(refs, refLabel.String)
				if explicit.Valid && explicit.Int64 != 0 {
					exp := blk["explicit_refs"].([]string)
					blk["explicit_refs"] = append(exp, refLabel.String)
				}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	for idx := range messages {
		if messages[idx].Role != "user" {
			continue
		}
		kept := make([]map[string]any, 0, len(messages[idx].Blocks))
		for _, blk := range messages[idx].Blocks {
			if t, _ := blk["type"].(string); t == "asset_refs" {
				continue
			}
			kept = append(kept, blk)
		}
		var combined []map[string]any
		if mg := groups[messages[idx].ID]; mg != nil {
			for _, refID := range mg.order {
				combined = append(combined, mg.byRef[refID])
			}
		}
		combined = append(combined, kept...)
		if combined == nil {
			combined = []map[string]any{}
		}
		messages[idx].Blocks = combined
	}
	return messages, nil
}

// ListMessages returns up to limit messages older than beforeSeq in ascending order.
func (s *Store) ListMessages(ctx context.Context, conversationID string, beforeSeq *int, limit int, turnIDs []string) ([]agentschema.AgentMessage, error) {
	if limit <= 0 {
		limit = 200
	}
	if turnIDs != nil && len(turnIDs) == 0 {
		return []agentschema.AgentMessage{}, nil
	}
	out := []agentschema.AgentMessage{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		where := `conversation_id = ?`
		args := []any{conversationID}
		if turnIDs != nil {
			ph := strings.Repeat("?,", len(turnIDs)-1) + "?"
			where += ` AND turn_id IN (` + ph + `)`
			for _, id := range turnIDs {
				args = append(args, id)
			}
		}
		if beforeSeq != nil {
			where += ` AND seq < ?`
			args = append(args, *beforeSeq)
		}
		args = append(args, max(1, limit))

		rows, err := conn.QueryContext(ctx, `SELECT `+messageColumnsSQL+` FROM agent_messages WHERE `+where+` ORDER BY seq DESC LIMIT ?`, args...)
		if err != nil {
			return err
		}
		var rev []agentschema.AgentMessage
		for rows.Next() {
			m, err := scanMessageRow(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			rev = append(rev, m)
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return rerr
		}
		_ = rows.Close()

		msgs := make([]agentschema.AgentMessage, len(rev))
		for i := range rev {
			msgs[i] = rev[len(rev)-1-i]
		}
		out, err = attachAssetRefBlocksOnConn(ctx, conn, msgs)
		return err
	}, db.WithMetricName("agent_history_messages"))
	return out, err
}

// GetMessage reads a single message with relational asset_refs attached.
func (s *Store) GetMessage(ctx context.Context, messageID string) (*agentschema.AgentMessage, error) {
	var out *agentschema.AgentMessage
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		m, err := scanMessageRow(conn.QueryRowContext(ctx, `SELECT `+messageColumnsSQL+` FROM agent_messages WHERE id = ?`, messageID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		attached, err := attachAssetRefBlocksOnConn(ctx, conn, []agentschema.AgentMessage{m})
		if err != nil {
			return err
		}
		out = &attached[0]
		return nil
	}, db.WithMetricName("agent_get_message"))
	return out, err
}

// UpdateMessageContent saves message text and blocks fenced by optional lease owner.
func (s *Store) UpdateMessageContent(ctx context.Context, messageID, text string, blocks []map[string]any, owner *string) error {
	if blocks == nil {
		blocks = []map[string]any{}
	}
	b, err := utils.MarshalNoEscapeHTML(blocks)
	if err != nil {
		return err
	}
	nowStr := utils.UTCNow(s.now())
	return s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireOwnerOnConn(ctx, conn, owner, "", messageID, "", s.now()); err != nil {
			return err
		}
		_, err := conn.ExecContext(
			ctx,
			`UPDATE agent_messages SET text = ?, blocks_json = ?, updated_at = ? WHERE id = ?`,
			text, string(b), nowStr, messageID,
		)
		return err
	}, db.WithMetricName("agent_update_message"))
}

// ListConversationImages returns image refs filtered by optional turnIDs and/or messageIDs.
func (s *Store) ListConversationImages(ctx context.Context, conversationID string, messageIDs, turnIDs []string) ([]ImageRecord, error) {
	if (turnIDs != nil && len(turnIDs) == 0) || (messageIDs != nil && len(messageIDs) == 0) {
		return []ImageRecord{}, nil
	}
	out := []ImageRecord{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		where := `i.conversation_id = ?`
		args := []any{conversationID}
		if turnIDs != nil {
			ph := strings.Repeat("?,", len(turnIDs)-1) + "?"
			where += ` AND i.turn_id IN (` + ph + `)`
			for _, id := range turnIDs {
				args = append(args, id)
			}
		}
		if messageIDs != nil {
			ph := strings.Repeat("?,", len(messageIDs)-1) + "?"
			where += ` AND i.message_id IN (` + ph + `)`
			for _, id := range messageIDs {
				args = append(args, id)
			}
		}
		rows, err := conn.QueryContext(ctx, imageSelectSQL+` WHERE `+where+` ORDER BY i.round_no ASC, i.role DESC, i.image_index ASC`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			ir, err := scanImageRow(rows)
			if err != nil {
				return err
			}
			out = append(out, ir)
		}
		return rows.Err()
	}, db.WithMetricName("agent_history_images"))
	return out, err
}

// GetImageByLabel fetches a single image row by (conversationID, refLabel) or (nil, nil).
func (s *Store) GetImageByLabel(ctx context.Context, conversationID, refLabel string) (*ImageRecord, error) {
	var out *ImageRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		ir, err := scanImageRow(conn.QueryRowContext(ctx, imageSelectSQL+` WHERE i.conversation_id = ? AND i.ref_label = ?`, conversationID, refLabel))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &ir
		return nil
	}, db.WithMetricName("agent_get_image_ref"))
	return out, err
}

// InsertPendingOutputImage appends one pending output row under turn lease ownership.
func (s *Store) InsertPendingOutputImage(
	ctx context.Context,
	conversationID, turnID, messageID string,
	roundNo int,
	itemID, prompt, mode string,
	owner *string,
) (*ImageRecord, error) {
	nowStr := utils.UTCNow(s.now())
	var out *ImageRecord
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireOwnerOnConn(ctx, conn, owner, turnID, "", "", s.now()); err != nil {
			return err
		}
		var maxIdx int
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COALESCE(MAX(image_index), 0) FROM agent_message_images WHERE conversation_id = ? AND round_no = ? AND role = 'output'`,
			conversationID, roundNo,
		).Scan(&maxIdx); err != nil {
			return err
		}
		idx := maxIdx + 1
		rowID := newID()
		refLabel := fmt.Sprintf("round-%d-image-%d", roundNo, idx)
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO agent_message_images (
				id, conversation_id, turn_id, message_id, round_no, image_index,
				role, ref_label, item_id, prompt, mode, status, created_at
			) VALUES (?, ?, ?, ?, ?, ?, 'output', ?, ?, ?, ?, 'pending', ?)`,
			rowID, conversationID, turnID, messageID, roundNo, idx, refLabel, itemID, prompt, mode, nowStr,
		); err != nil {
			return err
		}
		ir, err := scanImageRow(conn.QueryRowContext(ctx, imageSelectSQL+` WHERE i.id = ?`, rowID))
		if err != nil {
			return err
		}
		out = &ir
		return nil
	}, db.WithMetricName("agent_insert_pending_image"))
	return out, err
}

// SetImageJob binds a queued generation/edit job_id to rowID under turn lease ownership.
func (s *Store) SetImageJob(ctx context.Context, rowID, jobID string, owner *string) error {
	return s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		return s.SetImageJobOnConn(ctx, conn, rowID, jobID, owner)
	}, db.WithMetricName("agent_set_image_job"))
}

// SetImageJobOnConn links an image job while participating in the caller's transaction.
func (s *Store) SetImageJobOnConn(ctx context.Context, conn *sql.Conn, rowID, jobID string, owner *string) error {
	if err := requireOwnerOnConn(ctx, conn, owner, "", "", rowID, s.now()); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `UPDATE agent_message_images SET job_id = ? WHERE id = ?`, jobID, rowID)
	return err
}

// SettleImage records an image row's terminal outcome; deleted gallery entries become NULL image_id.
func (s *Store) SettleImage(ctx context.Context, rowID, status string, imageID, errMsg *string, owner *string) (*ImageRecord, error) {
	switch status {
	case "pending", "succeeded", "failed", "cancelled":
	default:
		return nil, fmt.Errorf("Unsupported image status: %s", status)
	}
	var out *ImageRecord
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireOwnerOnConn(ctx, conn, owner, "", "", rowID, s.now()); err != nil {
			return err
		}
		var effectiveImageID *string
		if imageID != nil && *imageID != "" {
			var one int
			gerr := conn.QueryRowContext(ctx, `SELECT 1 FROM gallery_entries WHERE id = ?`, *imageID).Scan(&one)
			if gerr == nil {
				effectiveImageID = imageID
			} else if !errors.Is(gerr, sql.ErrNoRows) {
				return gerr
			}
		}
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE agent_message_images SET status = ?, image_id = COALESCE(?, image_id), error = ? WHERE id = ?`,
			status, effectiveImageID, errMsg, rowID,
		); err != nil {
			return err
		}
		ir, err := scanImageRow(conn.QueryRowContext(ctx, imageSelectSQL+` WHERE i.id = ?`, rowID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &ir
		return nil
	}, db.WithMetricName("agent_settle_image"))
	return out, err
}

// ListReconcilableImagesForConversation returns pending/timed-out image rows across terminal turns.
func (s *Store) ListReconcilableImagesForConversation(ctx context.Context, conversationID string) ([]ImageRecord, error) {
	out := []ImageRecord{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			imageSelectSQL+`
			JOIN agent_turns AS t ON t.id = i.turn_id
			WHERE t.conversation_id = ?
			  AND t.status IN ('completed', 'failed', 'cancelled', 'interrupted')
			  AND (i.status = 'pending' OR (i.status = 'failed' AND i.job_id IS NOT NULL AND i.error = ?))`,
			conversationID, LegacyImageWaitTimeoutMsg,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			ir, err := scanImageRow(rows)
			if err != nil {
				return err
			}
			out = append(out, ir)
		}
		return rows.Err()
	}, db.WithMetricName("agent_pending_images"))
	return out, err
}

// ListPendingImagesForTurn returns pending output/input image rows for turnID.
func (s *Store) ListPendingImagesForTurn(ctx context.Context, turnID string) ([]ImageRecord, error) {
	out := []ImageRecord{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, imageSelectSQL+` WHERE i.turn_id = ? AND i.status = 'pending'`, turnID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			ir, err := scanImageRow(rows)
			if err != nil {
				return err
			}
			out = append(out, ir)
		}
		return rows.Err()
	}, db.WithMetricName("agent_pending_images"))
	return out, err
}
