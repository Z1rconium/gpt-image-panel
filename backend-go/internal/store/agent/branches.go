package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/agentrefs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func pathIDsOnConn(ctx context.Context, conn *sql.Conn, conversationID string, head *string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT id, parent_turn_id FROM agent_turns WHERE conversation_id = ?`, conversationID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	parents := make(map[string]*string)
	for rows.Next() {
		var id string
		var parent sql.NullString
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, err
		}
		parents[id] = nullStrPtr(parent)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var rev []string
	visited := make(map[string]bool)
	cur := head
	for cur != nil {
		id := *cur
		parent, ok := parents[id]
		if !ok || visited[id] {
			return nil, fmt.Errorf("%w: Invalid Agent branch", ErrTurnConflict)
		}
		rev = append(rev, id)
		visited[id] = true
		cur = parent
	}
	out := make([]string, len(rev))
	for i := range rev {
		out[i] = rev[len(rev)-1-i]
	}
	return out, nil
}

func branchTextOnConn(ctx context.Context, conn *sql.Conn, conversationID string, path []string, text string) (string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT turn_id, ref_label, image_index, role FROM agent_message_images WHERE conversation_id = ?`, conversationID)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()

	pathRounds := make(map[string]int, len(path))
	for idx, tid := range path {
		pathRounds[tid] = idx + 1
	}
	allowed := make(map[string]bool)
	type aliasKey struct {
		pathRound int
		imgIndex  int
	}
	aliases := make(map[aliasKey]string)
	for rows.Next() {
		var tid, refLabel, role string
		var imgIdx int
		if err := rows.Scan(&tid, &refLabel, &imgIdx, &role); err != nil {
			return "", err
		}
		pr, onPath := pathRounds[tid]
		if !onPath {
			continue
		}
		allowed[refLabel] = true
		if role == "output" {
			aliases[aliasKey{pr, imgIdx}] = refLabel
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	normalized, err := agentrefs.NormalizeChineseBranchMentions(text, func(roundStr, imgStr string) (string, error) {
		if len(roundStr) > 10 || len(imgStr) > 10 {
			return "", fmt.Errorf("%w: The mentioned image is not on this branch; attach it explicitly from Gallery", ErrAttachment)
		}
		rNo, err1 := strconv.Atoi(roundStr)
		iNo, err2 := strconv.Atoi(imgStr)
		if err1 != nil || err2 != nil {
			return "", fmt.Errorf("%w: The mentioned image is not on this branch; attach it explicitly from Gallery", ErrAttachment)
		}
		label, ok := aliases[aliasKey{rNo, iNo}]
		if !ok {
			return "", fmt.Errorf("%w: The mentioned image is not on this branch; attach it explicitly from Gallery", ErrAttachment)
		}
		return label, nil
	})
	if err != nil {
		return "", err
	}
	for _, label := range agentrefs.FindCanonicalMentions(normalized) {
		if !allowed[label] {
			return "", fmt.Errorf("%w: The mentioned image is not on this branch; attach it explicitly from Gallery", ErrAttachment)
		}
	}
	return normalized, nil
}

// SelectBranch switches selected_turn_id when expectedRevision matches branch_revision.
func (s *Store) SelectBranch(ctx context.Context, conversationID string, selectedTurnID *string, expectedRevision int) (bool, error) {
	nowStr := utils.UTCNow(s.now())
	var found bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var rev int
		err := conn.QueryRowContext(ctx, `SELECT branch_revision FROM agent_conversations WHERE id = ?`, conversationID).Scan(&rev)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		if rev != expectedRevision {
			return fmt.Errorf("%w: The selected branch changed in another tab. Reload before switching.", ErrTurnConflict)
		}
		if _, err := pathIDsOnConn(ctx, conn, conversationID, selectedTurnID); err != nil {
			return err
		}
		_, err = conn.ExecContext(
			ctx,
			`UPDATE agent_conversations SET selected_turn_id = ?, branch_revision = branch_revision + 1, updated_at = ? WHERE id = ?`,
			selectedTurnID, nowStr, conversationID,
		)
		return err
	}, db.WithMetricName("agent_select_branch"))
	return found, err
}

// PathTurnIDs resolves root-to-tip turn IDs ending at turnID.
func (s *Store) PathTurnIDs(ctx context.Context, conversationID string, turnID *string) ([]string, error) {
	var out []string
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var err error
		out, err = pathIDsOnConn(ctx, conn, conversationID, turnID)
		return err
	}, db.WithMetricName("agent_path_turn_ids"))
	return out, err
}

// BranchSnapshot reads a coherent conversation, branches, messages, and image_refs view for the active branch.
func (s *Store) BranchSnapshot(ctx context.Context, conversationID string, beforeSeq *int, limit int) (*BranchSnapshot, error) {
	if limit <= 0 {
		limit = 200
	}
	var out *BranchSnapshot
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
			return err
		}
		defer func() {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}()
		conv, err := scanConversationRow(conn.QueryRowContext(ctx, conversationSelectSQL+` WHERE c.id = ?`, conversationID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		path, err := pathIDsOnConn(ctx, conn, conversationID, conv.SelectedTurnID)
		if err != nil {
			return err
		}

		tRows, err := conn.QueryContext(
			ctx,
			`SELECT t.id, t.parent_turn_id, t.round_no, t.status, m.text
			 FROM agent_turns t JOIN agent_messages m ON m.id = t.user_message_id
			 WHERE t.conversation_id = ? ORDER BY t.round_no`,
			conversationID,
		)
		if err != nil {
			return err
		}
		depths := make(map[string]int)
		branches := []agentschema.AgentBranch{}
		for tRows.Next() {
			var tid, status, txt string
			var parent sql.NullString
			var roundNo int
			if err := tRows.Scan(&tid, &parent, &roundNo, &status, &txt); err != nil {
				_ = tRows.Close()
				return err
			}
			d := 1
			if parent.Valid {
				d = depths[parent.String] + 1
			}
			depths[tid] = d
			preview := txt
			if r := []rune(preview); len(r) > 120 {
				preview = string(r[:120])
			}
			branches = append(branches, agentschema.AgentBranch{
				ID:           tid,
				ParentTurnID: nullStrPtr(parent),
				RoundNo:      roundNo,
				PathRoundNo:  d,
				Preview:      preview,
				Status:       status,
			})
		}
		if rerr := tRows.Err(); rerr != nil {
			_ = tRows.Close()
			return rerr
		}
		_ = tRows.Close()

		messages := []agentschema.AgentMessage{}
		images := []ImageRecord{}
		if len(path) > 0 {
			ph := strings.Repeat("?,", len(path)-1) + "?"
			args := make([]any, 0, len(path)+3)
			args = append(args, conversationID)
			for _, id := range path {
				args = append(args, id)
			}
			where := `conversation_id = ? AND turn_id IN (` + ph + `)`
			if beforeSeq != nil {
				where += ` AND seq < ?`
				args = append(args, *beforeSeq)
			}
			args = append(args, max(1, limit))

			mRows, err := conn.QueryContext(ctx, `SELECT `+messageColumnsSQL+` FROM agent_messages WHERE `+where+` ORDER BY seq DESC LIMIT ?`, args...)
			if err != nil {
				return err
			}
			var revMsgs []agentschema.AgentMessage
			for mRows.Next() {
				m, err := scanMessageRow(mRows)
				if err != nil {
					_ = mRows.Close()
					return err
				}
				d := depths[m.TurnID]
				m.PathRoundNo = &d
				revMsgs = append(revMsgs, m)
			}
			if rerr := mRows.Err(); rerr != nil {
				_ = mRows.Close()
				return rerr
			}
			_ = mRows.Close()

			messages = make([]agentschema.AgentMessage, len(revMsgs))
			msgIDs := make([]string, len(revMsgs))
			for i := range revMsgs {
				messages[i] = revMsgs[len(revMsgs)-1-i]
				msgIDs[i] = messages[i].ID
			}
			messages, err = attachAssetRefBlocksOnConn(ctx, conn, messages)
			if err != nil {
				return err
			}
			if len(msgIDs) > 0 {
				mph := strings.Repeat("?,", len(msgIDs)-1) + "?"
				mArgs := make([]any, len(msgIDs))
				for i, id := range msgIDs {
					mArgs[i] = id
				}
				iRows, err := conn.QueryContext(ctx, imageSelectSQL+` WHERE i.message_id IN (`+mph+`) ORDER BY i.round_no, i.image_index`, mArgs...)
				if err != nil {
					return err
				}
				for iRows.Next() {
					ir, err := scanImageRow(iRows)
					if err != nil {
						_ = iRows.Close()
						return err
					}
					d := depths[ir.TurnID]
					ir.PathRoundNo = &d
					images = append(images, ir)
				}
				if rerr := iRows.Err(); rerr != nil {
					_ = iRows.Close()
					return rerr
				}
				_ = iRows.Close()
			}
		}

		out = &BranchSnapshot{
			Conversation: conv,
			Messages:     messages,
			Images:       images,
			Branches:     branches,
		}
		return nil
	}, db.WithMetricName("agent_branch_snapshot"))
	return out, err
}
