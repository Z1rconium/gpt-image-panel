// Package agent implements SQLite persistence for Agent conversations, branches, turns, messages, image refs, and replayable events.
package agent

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const (
	DefaultTitleMaxChars      = 40
	LegacyImageWaitTimeoutMsg = "Timed out waiting for the image job; it may still finish in the gallery."
)

var (
	// ErrConversationLimit indicates max conversation or max turns per conversation reached (HTTP 409).
	ErrConversationLimit = errors.New("agent conversation limit reached")
	// ErrTurnConflict indicates active turn or branch revision conflict (HTTP 409).
	ErrTurnConflict = errors.New("agent turn conflict")
	// ErrAttachment indicates an invalid or deleted gallery/asset attachment or mention (HTTP 422).
	ErrAttachment = errors.New("agent attachment error")
	// ErrAdmissionRateLimit indicates the durable per-IP rolling-minute limit was reached (HTTP 429).
	ErrAdmissionRateLimit = errors.New("agent admission rate limit reached")
	// ErrAdmissionCostLimit indicates the tracked rolling-day image spend limit was reached (HTTP 429).
	ErrAdmissionCostLimit = errors.New("agent tracked image cost limit reached")
	// ErrLeaseLost indicates a fenced write attempted by a stale turn runner.
	ErrLeaseLost = errors.New("Agent turn lease was lost")

	TerminalTurnStatuses = map[string]bool{
		"completed":   true,
		"failed":      true,
		"cancelled":   true,
		"interrupted": true,
	}

	messageStatusForTurn = map[string]string{
		"completed":   "complete",
		"failed":      "failed",
		"cancelled":   "cancelled",
		"interrupted": "interrupted",
	}
)

const conversationSelectSQL = `
	SELECT
		c.id, c.title, c.message_count, c.turn_count, c.created_at, c.updated_at,
		c.selected_turn_id, c.branch_revision,
		t.id AS active_turn_id
	FROM agent_conversations AS c
	LEFT JOIN agent_turns AS t
		ON t.conversation_id = c.id AND t.status IN ('queued', 'running')
`

const imageSelectSQL = `
	SELECT i.id, i.conversation_id, i.turn_id, i.message_id, i.round_no, i.image_index,
	       i.role, i.ref_label, i.image_id, i.job_id, i.item_id, i.prompt, i.mode,
	       i.status, i.error, i.created_at, e.filename
	FROM agent_message_images AS i
	LEFT JOIN gallery_entries AS e ON e.id = i.image_id
`

// TurnRecord mirrors one agent_turns row with parsed JSON maps.
type TurnRecord struct {
	ID                 string         `json:"id"`
	ConversationID     string         `json:"conversation_id"`
	RoundNo            int            `json:"round_no"`
	ClientTurnID       string         `json:"client_turn_id"`
	Status             string         `json:"status"`
	CancelRequested    bool           `json:"cancel_requested"`
	LeaseOwner         *string        `json:"lease_owner"`
	LeaseExpiresAt     *string        `json:"lease_expires_at"`
	RoundsUsed         int            `json:"rounds_used"`
	Model              string         `json:"model"`
	ImageParams        map[string]any `json:"image_params"`
	ErrorMessage       *string        `json:"error_message"`
	UserMessageID      string         `json:"user_message_id"`
	AssistantMessageID string         `json:"assistant_message_id"`
	CreatedAt          string         `json:"created_at"`
	StartedAt          *string        `json:"started_at"`
	FinishedAt         *string        `json:"finished_at"`
	ParentTurnID       *string        `json:"parent_turn_id"`
	WebSearchEnabled   bool           `json:"web_search_enabled"`
	ExecutionSnapshot  map[string]any `json:"execution_snapshot"`
}

// ImageRecord mirrors one agent_message_images row joined with gallery filename.
type ImageRecord struct {
	ID             string  `json:"id"`
	ConversationID string  `json:"conversation_id"`
	TurnID         string  `json:"turn_id"`
	MessageID      string  `json:"message_id"`
	RoundNo        int     `json:"round_no"`
	ImageIndex     int     `json:"image_index"`
	Role           string  `json:"role"`
	RefLabel       string  `json:"ref_label"`
	ImageID        *string `json:"image_id"`
	JobID          *string `json:"job_id"`
	ItemID         *string `json:"item_id"`
	Prompt         string  `json:"prompt"`
	Mode           string  `json:"mode"`
	Status         string  `json:"status"`
	Error          *string `json:"error"`
	Filename       *string `json:"filename"`
	CreatedAt      string  `json:"created_at"`
	PathRoundNo    *int    `json:"path_round_no,omitempty"`
}

// BranchSnapshot holds one coherent branch-aware conversation snapshot.
type BranchSnapshot struct {
	Conversation agentschema.AgentConversationSummary
	Messages     []agentschema.AgentMessage
	Images       []ImageRecord
	Branches     []agentschema.AgentBranch
}

// TurnEventRecord mirrors one row in agent_turn_events.
type TurnEventRecord struct {
	Seq  int64          `json:"seq"`
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// Store implements SQLite repositories for the Agent domain.
type Store struct {
	db       *db.DB
	cfgStore *config.Store
	nowFn    func() time.Time
}

// NewStore creates an Agent Store.
func NewStore(database *db.DB, cfgStore *config.Store) *Store {
	return &Store{
		db:       database,
		cfgStore: cfgStore,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
}

func (s *Store) now() time.Time {
	return s.nowFn().UTC()
}

func (s *Store) config() *config.Config {
	if s.cfgStore != nil {
		return s.cfgStore.Load()
	}
	return nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func titleFromText(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	r := []rune(collapsed)
	if len(r) > DefaultTitleMaxChars {
		return string(r[:DefaultTitleMaxChars])
	}
	return collapsed
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func scanConversationRow(scanner interface{ Scan(...any) error }) (agentschema.AgentConversationSummary, error) {
	var c agentschema.AgentConversationSummary
	var selTurn, actTurn sql.NullString
	err := scanner.Scan(
		&c.ID, &c.Title, &c.MessageCount, &c.TurnCount,
		&c.CreatedAt, &c.UpdatedAt, &selTurn, &c.BranchRevision, &actTurn,
	)
	if err != nil {
		return c, err
	}
	c.SelectedTurnID = nullStrPtr(selTurn)
	c.ActiveTurnID = nullStrPtr(actTurn)
	return c, nil
}

func scanTurnRow(scanner interface{ Scan(...any) error }) (*TurnRecord, error) {
	var t TurnRecord
	var cancelReq, webSearch int
	var leaseOwner, leaseExp, imgParamsJSON, errMsg, startedAt, finishedAt, parentID, snapJSON sql.NullString
	var model sql.NullString
	err := scanner.Scan(
		&t.ID, &t.ConversationID, &t.RoundNo, &t.ClientTurnID, &t.Status, &cancelReq,
		&leaseOwner, &leaseExp, &t.RoundsUsed, &model, &imgParamsJSON, &errMsg,
		&t.UserMessageID, &t.AssistantMessageID, &t.CreatedAt, &startedAt, &finishedAt,
		&parentID, &webSearch, &snapJSON,
	)
	if err != nil {
		return nil, err
	}
	t.CancelRequested = cancelReq != 0
	t.WebSearchEnabled = webSearch != 0
	t.LeaseOwner = nullStrPtr(leaseOwner)
	t.LeaseExpiresAt = nullStrPtr(leaseExp)
	t.Model = model.String
	t.ErrorMessage = nullStrPtr(errMsg)
	t.StartedAt = nullStrPtr(startedAt)
	t.FinishedAt = nullStrPtr(finishedAt)
	t.ParentTurnID = nullStrPtr(parentID)

	t.ImageParams = map[string]any{}
	if strings.TrimSpace(imgParamsJSON.String) != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(imgParamsJSON.String), &parsed) == nil && parsed != nil {
			t.ImageParams = parsed
		}
	}
	t.ExecutionSnapshot = map[string]any{}
	if strings.TrimSpace(snapJSON.String) != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(snapJSON.String), &parsed) == nil && parsed != nil {
			t.ExecutionSnapshot = parsed
		}
	}
	return &t, nil
}

const turnColumnsSQL = `id, conversation_id, round_no, client_turn_id, status, cancel_requested,
	lease_owner, lease_expires_at, rounds_used, model, image_params_json, error_message,
	user_message_id, assistant_message_id, created_at, started_at, finished_at,
	parent_turn_id, web_search_enabled, execution_snapshot_json`

func scanMessageRow(scanner interface{ Scan(...any) error }) (agentschema.AgentMessage, error) {
	var m agentschema.AgentMessage
	var blocksJSON sql.NullString
	err := scanner.Scan(
		&m.ID, &m.TurnID, &m.Seq, &m.RoundNo, &m.Role, &m.Text,
		&blocksJSON, &m.Status, &m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		return m, err
	}
	m.Blocks = []map[string]any{}
	if strings.TrimSpace(blocksJSON.String) != "" {
		var parsed []map[string]any
		if json.Unmarshal([]byte(blocksJSON.String), &parsed) == nil && parsed != nil {
			m.Blocks = parsed
		}
	}
	return m, nil
}

const messageColumnsSQL = `id, turn_id, seq, round_no, role, text, blocks_json, status, created_at, updated_at`

func scanImageRow(scanner interface{ Scan(...any) error }) (ImageRecord, error) {
	var r ImageRecord
	var imgID, jobID, itemID, prompt, errStr, filename sql.NullString
	err := scanner.Scan(
		&r.ID, &r.ConversationID, &r.TurnID, &r.MessageID, &r.RoundNo, &r.ImageIndex,
		&r.Role, &r.RefLabel, &imgID, &jobID, &itemID, &prompt, &r.Mode,
		&r.Status, &errStr, &r.CreatedAt, &filename,
	)
	if err != nil {
		return r, err
	}
	r.ImageID = nullStrPtr(imgID)
	r.JobID = nullStrPtr(jobID)
	r.ItemID = nullStrPtr(itemID)
	r.Prompt = prompt.String
	r.Error = nullStrPtr(errStr)
	r.Filename = nullStrPtr(filename)
	return r, nil
}

func requireOwnerOnConn(ctx context.Context, conn *sql.Conn, owner *string, turnID, messageID, imageRowID string, now time.Time) error {
	if owner == nil {
		return nil
	}
	if messageID != "" {
		var tid sql.NullString
		err := conn.QueryRowContext(ctx, `SELECT turn_id FROM agent_messages WHERE id = ?`, messageID).Scan(&tid)
		if errors.Is(err, sql.ErrNoRows) || !tid.Valid {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		turnID = tid.String
	}
	if imageRowID != "" {
		var tid sql.NullString
		err := conn.QueryRowContext(ctx, `SELECT turn_id FROM agent_message_images WHERE id = ?`, imageRowID).Scan(&tid)
		if errors.Is(err, sql.ErrNoRows) || !tid.Valid {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		turnID = tid.String
	}
	var status string
	var leaseOwner, leaseExpiresAt sql.NullString
	err := conn.QueryRowContext(ctx, `SELECT status, lease_owner, lease_expires_at FROM agent_turns WHERE id = ?`, turnID).
		Scan(&status, &leaseOwner, &leaseExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return err
	}
	nowStr := utils.UTCNow(now)
	if status != "running" || !leaseOwner.Valid || leaseOwner.String != *owner || !leaseExpiresAt.Valid || leaseExpiresAt.String <= nowStr {
		return ErrLeaseLost
	}
	return nil
}
