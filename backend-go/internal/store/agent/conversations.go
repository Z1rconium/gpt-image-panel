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

func (s *Store) maxConversations() int {
	if cfg := s.config(); cfg != nil && cfg.AgentMaxConversations > 0 {
		return cfg.AgentMaxConversations
	}
	return 200
}

// CreateConversation creates a new Agent conversation up to AgentMaxConversations.
func (s *Store) CreateConversation(ctx context.Context, title string) (*agentschema.AgentConversationSummary, error) {
	maxConvs := s.maxConversations()
	nowStr := utils.UTCNow(s.now())
	convID := newID()
	cleanTitle := strings.Join(strings.Fields(title), " ")
	if r := []rune(cleanTitle); len(r) > 200 {
		cleanTitle = string(r[:200])
	}
	titleIsAuto := 1
	if cleanTitle != "" {
		titleIsAuto = 0
	}

	var out *agentschema.AgentConversationSummary
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var count int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_conversations`).Scan(&count); err != nil {
			return err
		}
		if count >= maxConvs {
			return fmt.Errorf("%w: At most %d Agent conversations are kept. Delete one first.", ErrConversationLimit, maxConvs)
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO agent_conversations (id, title, title_is_auto, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
			convID, cleanTitle, titleIsAuto, nowStr, nowStr,
		); err != nil {
			return err
		}
		c, err := scanConversationRow(conn.QueryRowContext(ctx, conversationSelectSQL+` WHERE c.id = ?`, convID))
		if err != nil {
			return err
		}
		out = &c
		return nil
	}, db.WithMetricName("agent_create_conversation"))
	return out, err
}

// ListConversations returns conversations ordered by updated_at DESC, id DESC.
func (s *Store) ListConversations(ctx context.Context, limit int) ([]agentschema.AgentConversationSummary, error) {
	if limit <= 0 {
		limit = s.maxConversations()
	}
	out := []agentschema.AgentConversationSummary{}
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, conversationSelectSQL+` ORDER BY c.updated_at DESC, c.id DESC LIMIT ?`, max(1, limit))
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			c, err := scanConversationRow(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	}, db.WithMetricName("agent_list_conversations"))
	return out, err
}

// GetConversation reads one Agent conversation summary or (nil, nil) if missing.
func (s *Store) GetConversation(ctx context.Context, conversationID string) (*agentschema.AgentConversationSummary, error) {
	var out *agentschema.AgentConversationSummary
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		c, err := scanConversationRow(conn.QueryRowContext(ctx, conversationSelectSQL+` WHERE c.id = ?`, conversationID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &c
		return nil
	}, db.WithMetricName("agent_get_conversation"))
	return out, err
}

// RenameConversation sets title explicitly and returns the updated summary or (nil, nil).
func (s *Store) RenameConversation(ctx context.Context, conversationID, title string) (*agentschema.AgentConversationSummary, error) {
	cleanTitle := strings.Join(strings.Fields(title), " ")
	if r := []rune(cleanTitle); len(r) > 200 {
		cleanTitle = string(r[:200])
	}
	nowStr := utils.UTCNow(s.now())
	var out *agentschema.AgentConversationSummary
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE agent_conversations SET title = ?, title_is_auto = 0, updated_at = ? WHERE id = ?`,
			cleanTitle, nowStr, conversationID,
		)
		if err != nil {
			return err
		}
		aff, _ := res.RowsAffected()
		if aff == 0 {
			return nil
		}
		c, err := scanConversationRow(conn.QueryRowContext(ctx, conversationSelectSQL+` WHERE c.id = ?`, conversationID))
		if err != nil {
			return err
		}
		out = &c
		return nil
	}, db.WithMetricName("agent_rename_conversation"))
	return out, err
}

// DeleteConversation removes conversationID and cascades to turns/messages/events.
func (s *Store) DeleteConversation(ctx context.Context, conversationID string) (bool, error) {
	var deleted bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM agent_conversations WHERE id = ?`, conversationID)
		if err != nil {
			return err
		}
		aff, _ := res.RowsAffected()
		deleted = aff > 0
		return nil
	}, db.WithMetricName("agent_delete_conversation"))
	return deleted, err
}
