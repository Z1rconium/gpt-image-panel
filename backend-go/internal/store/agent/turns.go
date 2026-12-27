package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/agentrefs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

type assetGroup struct {
	alias            string
	collectionID     *string
	imageIDs         []string
	explicitImageIDs map[string]bool
}

func loadAssetGroupsOnConn(ctx context.Context, conn *sql.Conn, messageID string) ([]assetGroup, error) {
	rows, err := conn.QueryContext(
		ctx,
		`SELECT r.id AS ref_id, r.alias, r.collection_id, i.image_id, a.explicit
		 FROM agent_message_asset_refs r
		 LEFT JOIN agent_message_asset_ref_images a ON a.asset_ref_id = r.id
		 LEFT JOIN agent_message_images i ON i.id = a.input_image_row_id
		 WHERE r.message_id = ?
		 ORDER BY r.position, a.position`,
		messageID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var order []string
	byID := make(map[string]*assetGroup)
	for rows.Next() {
		var refID, alias string
		var colID, imageID sql.NullString
		var explicit sql.NullInt64
		if err := rows.Scan(&refID, &alias, &colID, &imageID, &explicit); err != nil {
			return nil, err
		}
		g := byID[refID]
		if g == nil {
			g = &assetGroup{
				alias:            alias,
				collectionID:     nullStrPtr(colID),
				explicitImageIDs: make(map[string]bool),
			}
			byID[refID] = g
			order = append(order, refID)
		}
		if imageID.Valid {
			g.imageIDs = append(g.imageIDs, imageID.String)
			if explicit.Valid && explicit.Int64 != 0 {
				g.explicitImageIDs[imageID.String] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]assetGroup, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out, nil
}

func resolveAssetGroupsOnConn(
	ctx context.Context,
	conn *sql.Conn,
	text string,
	attachmentIDs *[]string,
	explicitIDs map[string]bool,
	assetCollectionIDs []string,
	sourceGroups []assetGroup,
	maxAttachments int,
) ([]assetGroup, error) {
	attSet := make(map[string]bool, len(*attachmentIDs))
	for _, id := range *attachmentIDs {
		attSet[id] = true
	}
	groups := make([]assetGroup, 0, len(sourceGroups)+len(assetCollectionIDs))
	snapshotColIDs := make(map[string]bool)

	for _, src := range sourceGroups {
		if !agentrefs.HasAssetAliasMention(text, src.alias) {
			continue
		}
		var kept []string
		keptExplicit := make(map[string]bool)
		for _, id := range src.imageIDs {
			if attSet[id] {
				kept = append(kept, id)
				if src.explicitImageIDs[id] {
					keptExplicit[id] = true
				}
			}
		}
		if len(kept) == 0 {
			continue
		}
		groups = append(groups, assetGroup{
			alias:            src.alias,
			collectionID:     src.collectionID,
			imageIDs:         kept,
			explicitImageIDs: keptExplicit,
		})
		if src.collectionID != nil && *src.collectionID != "" {
			snapshotColIDs[*src.collectionID] = true
		}
	}

	seenCols := make(map[string]bool, len(assetCollectionIDs))
	for _, colID := range assetCollectionIDs {
		if seenCols[colID] || snapshotColIDs[colID] {
			continue
		}
		seenCols[colID] = true
		var alias sql.NullString
		err := conn.QueryRowContext(ctx, `SELECT asset_alias FROM gallery_collections WHERE id = ?`, colID).Scan(&alias)
		if errors.Is(err, sql.ErrNoRows) || !alias.Valid || alias.String == "" {
			return nil, fmt.Errorf("%w: An asset pack no longer exists", ErrAttachment)
		}
		if err != nil {
			return nil, err
		}
		colImages, err := gallery.ListCollectionReferenceImageIDsOnConn(ctx, conn, colID)
		if err != nil {
			return nil, err
		}
		deduped := make([]string, 0, len(colImages))
		seenImg := make(map[string]bool, len(colImages))
		for _, id := range colImages {
			if !seenImg[id] {
				seenImg[id] = true
				deduped = append(deduped, id)
			}
		}
		if len(deduped) == 0 {
			return nil, fmt.Errorf("%w: An asset pack has no supported images", ErrAttachment)
		}
		expSet := make(map[string]bool)
		for _, id := range deduped {
			if !attSet[id] {
				attSet[id] = true
				*attachmentIDs = append(*attachmentIDs, id)
			}
			if explicitIDs[id] {
				expSet[id] = true
			}
		}
		colCopy := colID
		groups = append(groups, assetGroup{
			alias:            alias.String,
			collectionID:     &colCopy,
			imageIDs:         deduped,
			explicitImageIDs: expSet,
		})
	}

	if len(*attachmentIDs) > maxAttachments {
		return nil, fmt.Errorf("%w: At most %d images can be attached to one message", ErrAttachment, maxAttachments)
	}
	return groups, nil
}

// CreateTurnParams supplies normalized parameters to Store.CreateTurn.
type CreateTurnParams struct {
	ClientTurnID       string
	Text               string
	AttachmentImageIDs []string
	AssetCollectionIDs []string
	Model              string
	ImageParams        map[string]any
	LeaseExpiresAt     string
	Action             string
	SourceTurnID       *string
	BranchRevision     *int
	WebSearchEnabled   bool
	ExecutionSnapshot  map[string]any
	ClientIP           string
}

const (
	admissionCostWindow = 24 * time.Hour
	admissionPurgeBatch = 1000
)

// PurgeExpiredAdmissions runs even when limits have since been disabled.
// Both rolling limits use the turn's acceptance time, including late costs.
// Keep idle passes read-only and bound each SQLite write transaction.
func (s *Store) PurgeExpiredAdmissions(ctx context.Context) (int64, error) {
	cutoff := utils.UTCNow(s.now().Add(-admissionCostWindow))
	var expired bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM agent_admission_ledger WHERE created_at <= ?)`, cutoff,
		).Scan(&expired)
	}, db.WithMetricName("agent_admission_expired"))
	if err != nil || !expired {
		return 0, err
	}
	var deleted int64
	err = s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			`DELETE FROM agent_admission_ledger WHERE rowid IN (
				SELECT rowid FROM agent_admission_ledger
				WHERE created_at <= ? ORDER BY created_at LIMIT ?
			)`, cutoff, admissionPurgeBatch)
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		return err
	}, db.WithMetricName("agent_purge_admissions"))
	return deleted, err
}

func checkAdmissionOnConn(ctx context.Context, conn *sql.Conn, cfg *config.Config, clientIP string, now time.Time) error {
	if clientIP == "" {
		return nil
	}
	if limit := cfg.AgentMaxTurnsPerIPPerMinute; limit > 0 {
		var count int
		if err := conn.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM agent_admission_ledger WHERE client_ip = ? AND created_at > ?`,
			clientIP, utils.UTCNow(now.Add(-time.Minute)),
		).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return fmt.Errorf("%w: At most %d new Agent turns per minute are allowed for this client.", ErrAdmissionRateLimit, limit)
		}
	}
	if limit := cfg.AgentMaxTrackedImageCostUSDPerDay; limit > 0 {
		var spent float64
		if err := conn.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(tracked_cost_usd), 0) FROM agent_admission_ledger WHERE client_ip = ? AND created_at > ?`,
			clientIP, utils.UTCNow(now.Add(-admissionCostWindow)),
		).Scan(&spent); err != nil {
			return err
		}
		if spent >= limit {
			return fmt.Errorf("%w: The tracked image spending limit of $%.2f per day has been reached.", ErrAdmissionCostLimit, limit)
		}
	}
	return nil
}

// CreateTurn atomically inserts a new queued turn with user/assistant messages or returns an idempotent client_turn_id replay.
// Returns (nil, false, nil) when the conversation does not exist.
func (s *Store) CreateTurn(ctx context.Context, conversationID string, p CreateTurnParams) (*TurnRecord, bool, error) {
	maxTurns := 100
	maxAtts := 8
	cfg := s.config()
	clientIP := ""
	if cfg != nil {
		if cfg.AgentMaxTurnsPerIPPerMinute > 0 || cfg.AgentMaxTrackedImageCostUSDPerDay > 0 {
			clientIP = strings.TrimSpace(p.ClientIP)
		}
		if cfg.AgentMaxTurnsPerConv > 0 {
			maxTurns = cfg.AgentMaxTurnsPerConv
		}
		if cfg.AgentMaxAttachmentsPerMsg > 0 {
			maxAtts = cfg.AgentMaxAttachmentsPerMsg
		}
	}
	action := p.Action
	if action == "" {
		action = "continue"
	}
	now := s.now()
	nowStr := utils.UTCNow(now)

	var (
		out     *TurnRecord
		created bool
	)
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var convTitle string
		var titleIsAuto int
		var turnCount, branchRev int
		var selTurn sql.NullString
		err := conn.QueryRowContext(
			ctx,
			`SELECT title, title_is_auto, turn_count, selected_turn_id, branch_revision FROM agent_conversations WHERE id = ?`,
			conversationID,
		).Scan(&convTitle, &titleIsAuto, &turnCount, &selTurn, &branchRev)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		existing, eerr := scanTurnRow(conn.QueryRowContext(
			ctx,
			`SELECT `+turnColumnsSQL+` FROM agent_turns WHERE conversation_id = ? AND client_turn_id = ?`,
			conversationID, p.ClientTurnID,
		))
		if eerr == nil {
			out = existing
			created = false
			return nil
		}
		if !errors.Is(eerr, sql.ErrNoRows) {
			return eerr
		}

		if p.BranchRevision != nil && *p.BranchRevision != branchRev {
			return fmt.Errorf("%w: The selected branch changed in another tab. Reload before continuing.", ErrTurnConflict)
		}

		parentID := nullStrPtr(selTurn)
		regenerating := false
		var sourceGroups []assetGroup
		text := p.Text
		assetColIDs := p.AssetCollectionIDs
		attImgIDs := p.AttachmentImageIDs
		imgParams := p.ImageParams

		if action != "continue" {
			if p.SourceTurnID == nil {
				return fmt.Errorf("%w: The source turn is not on the selected branch", ErrTurnConflict)
			}
			srcTurn, serr := scanTurnRow(conn.QueryRowContext(
				ctx,
				`SELECT `+turnColumnsSQL+` FROM agent_turns WHERE id = ? AND conversation_id = ?`,
				*p.SourceTurnID, conversationID,
			))
			if errors.Is(serr, sql.ErrNoRows) {
				return fmt.Errorf("%w: The source turn is not on the selected branch", ErrTurnConflict)
			}
			if serr != nil {
				return serr
			}
			selectedPath, perr := pathIDsOnConn(ctx, conn, conversationID, parentID)
			if perr != nil {
				return perr
			}
			onPath := false
			for _, id := range selectedPath {
				if id == srcTurn.ID {
					onPath = true
					break
				}
			}
			if !onPath {
				return fmt.Errorf("%w: The source turn is not on the selected branch", ErrTurnConflict)
			}
			parentID = srcTurn.ParentTurnID
			sourceGroups, err = loadAssetGroupsOnConn(ctx, conn, srcTurn.UserMessageID)
			if err != nil {
				return err
			}
			if action == "regenerate" {
				regenerating = true
				if err := conn.QueryRowContext(ctx, `SELECT text FROM agent_messages WHERE id = ?`, srcTurn.UserMessageID).Scan(&text); err != nil {
					return err
				}
				assetColIDs = nil
				iRows, ierr := conn.QueryContext(ctx, `SELECT image_id FROM agent_message_images WHERE turn_id = ? AND role = 'input' ORDER BY image_index`, srcTurn.ID)
				if ierr != nil {
					return ierr
				}
				var regAtts []string
				for iRows.Next() {
					var gid sql.NullString
					if err := iRows.Scan(&gid); err != nil {
						_ = iRows.Close()
						return err
					}
					if !gid.Valid {
						_ = iRows.Close()
						return fmt.Errorf("%w: An original attachment was deleted; edit the message to choose new attachments", ErrAttachment)
					}
					regAtts = append(regAtts, gid.String)
				}
				if rerr := iRows.Err(); rerr != nil {
					_ = iRows.Close()
					return rerr
				}
				_ = iRows.Close()
				attImgIDs = regAtts
				imgParams = srcTurn.ImageParams
			}
		} else if p.SourceTurnID != nil {
			return fmt.Errorf("%w: source_turn_id requires edit or regenerate", ErrTurnConflict)
		}

		pathIDs, err := pathIDsOnConn(ctx, conn, conversationID, parentID)
		if err != nil {
			return err
		}
		text, err = branchTextOnConn(ctx, conn, conversationID, pathIDs, text)
		if err != nil {
			return err
		}

		var one int
		err = conn.QueryRowContext(ctx, `SELECT 1 FROM agent_turns WHERE conversation_id = ? AND status IN ('queued', 'running') LIMIT 1`, conversationID).Scan(&one)
		if err == nil {
			return fmt.Errorf("%w: This conversation already has a turn in progress", ErrTurnConflict)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if turnCount >= maxTurns {
			return fmt.Errorf("%w: A conversation holds at most %d turns. Start a new one.", ErrConversationLimit, maxTurns)
		}
		if err := checkAdmissionOnConn(ctx, conn, cfg, clientIP, now); err != nil {
			return err
		}

		dedupAtts := make([]string, 0, len(attImgIDs))
		explicitSet := make(map[string]bool, len(attImgIDs))
		for _, id := range attImgIDs {
			if id != "" && !explicitSet[id] {
				explicitSet[id] = true
				dedupAtts = append(dedupAtts, id)
			}
		}
		if len(dedupAtts) > 0 {
			ph := strings.Repeat("?,", len(dedupAtts)-1) + "?"
			args := make([]any, len(dedupAtts))
			for i, id := range dedupAtts {
				args[i] = id
			}
			fRows, ferr := conn.QueryContext(ctx, `SELECT id FROM gallery_entries WHERE id IN (`+ph+`)`, args...)
			if ferr != nil {
				return ferr
			}
			found := make(map[string]bool, len(dedupAtts))
			for fRows.Next() {
				var fid string
				if err := fRows.Scan(&fid); err != nil {
					_ = fRows.Close()
					return err
				}
				found[fid] = true
			}
			if rerr := fRows.Err(); rerr != nil {
				_ = fRows.Close()
				return rerr
			}
			_ = fRows.Close()
			for _, id := range dedupAtts {
				if !found[id] {
					return fmt.Errorf("%w: An attached gallery image no longer exists", ErrAttachment)
				}
			}
		}

		var assetGroups []assetGroup
		if regenerating {
			assetGroups = sourceGroups
		} else {
			assetGroups, err = resolveAssetGroupsOnConn(ctx, conn, text, &dedupAtts, explicitSet, assetColIDs, sourceGroups, maxAtts)
			if err != nil {
				return err
			}
		}

		var maxRound, maxSeq int
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(round_no), 0) FROM agent_turns WHERE conversation_id = ?`, conversationID).Scan(&maxRound); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM agent_messages WHERE conversation_id = ?`, conversationID).Scan(&maxSeq); err != nil {
			return err
		}
		roundNo := maxRound + 1
		turnID := newID()
		userMsgID := newID()
		assistMsgID := newID()

		if imgParams == nil {
			imgParams = map[string]any{}
		}
		ipBytes, err := utils.MarshalNoEscapeHTML(imgParams)
		if err != nil {
			return err
		}
		snap := p.ExecutionSnapshot
		if snap == nil {
			snap = map[string]any{}
		}
		snapBytes, err := utils.MarshalNoEscapeHTML(snap)
		if err != nil {
			return err
		}
		wsInt := 0
		if p.WebSearchEnabled {
			wsInt = 1
		}

		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO agent_turns (
				id, conversation_id, round_no, client_turn_id, status, model,
				image_params_json, lease_expires_at, user_message_id,
				assistant_message_id, created_at, parent_turn_id, web_search_enabled,
				execution_snapshot_json
			) VALUES (?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			turnID, conversationID, roundNo, p.ClientTurnID, p.Model,
			string(ipBytes), p.LeaseExpiresAt, userMsgID, assistMsgID, nowStr,
			parentID, wsInt, string(snapBytes),
		); err != nil {
			return err
		}
		if clientIP != "" {
			if _, err := conn.ExecContext(ctx,
				`INSERT INTO agent_admission_ledger (turn_id, client_ip, created_at) VALUES (?, ?, ?)`,
				turnID, clientIP, nowStr,
			); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO agent_messages (
				id, conversation_id, turn_id, seq, round_no, role, text,
				blocks_json, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'user', ?, '[]', 'complete', ?, ?)`,
			userMsgID, conversationID, turnID, maxSeq+1, roundNo, text, nowStr, nowStr,
		); err != nil {
			return err
		}
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO agent_messages (
				id, conversation_id, turn_id, seq, round_no, role, text,
				blocks_json, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'assistant', '', '[]', 'streaming', ?, ?)`,
			assistMsgID, conversationID, turnID, maxSeq+2, roundNo, nowStr, nowStr,
		); err != nil {
			return err
		}

		inputRowIDs := make(map[string]string, len(dedupAtts))
		for idx, gid := range dedupAtts {
			rowID := newID()
			inputRowIDs[gid] = rowID
			refLabel := fmt.Sprintf("round-%d-input-%d", roundNo, idx+1)
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO agent_message_images (
					id, conversation_id, turn_id, message_id, round_no, image_index,
					role, ref_label, image_id, prompt, mode, status, created_at
				) VALUES (?, ?, ?, ?, ?, ?, 'input', ?, ?, '', 'generate', 'succeeded', ?)`,
				rowID, conversationID, turnID, userMsgID, roundNo, idx+1, refLabel, gid, nowStr,
			); err != nil {
				return err
			}
		}

		for pos, grp := range assetGroups {
			refID := newID()
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO agent_message_asset_refs (id, conversation_id, turn_id, message_id, position, alias, collection_id)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				refID, conversationID, turnID, userMsgID, pos, grp.alias, grp.collectionID,
			); err != nil {
				return err
			}
			for mPos, imgID := range grp.imageIDs {
				exp := 0
				if grp.explicitImageIDs[imgID] {
					exp = 1
				}
				if _, err := conn.ExecContext(
					ctx,
					`INSERT INTO agent_message_asset_ref_images (asset_ref_id, input_image_row_id, position, explicit)
					 VALUES (?, ?, ?, ?)`,
					refID, inputRowIDs[imgID], mPos, exp,
				); err != nil {
					return err
				}
			}
		}

		nextTitle := convTitle
		if titleIsAuto != 0 && nextTitle == "" {
			nextTitle = titleFromText(text)
		}
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE agent_conversations
			 SET title = ?, message_count = message_count + 2, turn_count = turn_count + 1,
			     updated_at = ?, selected_turn_id = ?, branch_revision = branch_revision + 1
			 WHERE id = ?`,
			nextTitle, nowStr, turnID, conversationID,
		); err != nil {
			return err
		}

		tr, err := scanTurnRow(conn.QueryRowContext(ctx, `SELECT `+turnColumnsSQL+` FROM agent_turns WHERE id = ?`, turnID))
		if err != nil {
			return err
		}
		out = tr
		created = true
		return nil
	}, db.WithMetricName("agent_create_turn"))
	return out, created, err
}

// GetTurn fetches one turn by ID or (nil, nil).
func (s *Store) GetTurn(ctx context.Context, turnID string) (*TurnRecord, error) {
	var out *TurnRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		tr, err := scanTurnRow(conn.QueryRowContext(ctx, `SELECT `+turnColumnsSQL+` FROM agent_turns WHERE id = ?`, turnID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = tr
		return nil
	}, db.WithMetricName("agent_get_turn"))
	return out, err
}

// GetTurnByClientID fetches a turn by (conversationID, clientTurnID) or (nil, nil).
func (s *Store) GetTurnByClientID(ctx context.Context, conversationID, clientTurnID string) (*TurnRecord, error) {
	var out *TurnRecord
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		tr, err := scanTurnRow(conn.QueryRowContext(
			ctx,
			`SELECT `+turnColumnsSQL+` FROM agent_turns WHERE conversation_id = ? AND client_turn_id = ?`,
			conversationID, clientTurnID,
		))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = tr
		return nil
	}, db.WithMetricName("agent_replay_turn"))
	return out, err
}

// ClaimTurn atomically moves a queued turn to running under owner.
func (s *Store) ClaimTurn(ctx context.Context, turnID, owner string, leaseExpiresAt time.Time) (bool, error) {
	nowStr := utils.UTCNow(s.now())
	expStr := utils.UTCNow(leaseExpiresAt)
	var claimed bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE agent_turns SET status = 'running', lease_owner = ?, lease_expires_at = ?, started_at = ? WHERE id = ? AND status = 'queued'`,
			owner, expStr, nowStr, turnID,
		)
		if err != nil {
			return err
		}
		aff, _ := res.RowsAffected()
		claimed = aff > 0
		return nil
	}, db.WithMetricName("agent_claim_turn"))
	return claimed, err
}

// RenewTurnLease extends lease_expires_at if turnID is running under owner and not yet expired.
func (s *Store) RenewTurnLease(ctx context.Context, turnID, owner string, leaseExpiresAt time.Time) (bool, error) {
	nowStr := utils.UTCNow(s.now())
	expStr := utils.UTCNow(leaseExpiresAt)
	var ok bool
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(
			ctx,
			`UPDATE agent_turns SET lease_expires_at = ? WHERE id = ? AND status = 'running' AND lease_owner = ? AND lease_expires_at > ?`,
			expStr, turnID, owner, nowStr,
		)
		if err != nil {
			return err
		}
		aff, _ := res.RowsAffected()
		ok = aff > 0
		return nil
	}, db.WithMetricName("agent_renew_lease"))
	return ok, err
}

// RequestTurnCancel flags an active turn for cooperative cancellation and returns the current turn row (or nil, nil).
func (s *Store) RequestTurnCancel(ctx context.Context, turnID string) (*TurnRecord, error) {
	var out *TurnRecord
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE agent_turns SET cancel_requested = 1 WHERE id = ? AND status IN ('queued', 'running')`, turnID); err != nil {
			return err
		}
		tr, err := scanTurnRow(conn.QueryRowContext(ctx, `SELECT `+turnColumnsSQL+` FROM agent_turns WHERE id = ?`, turnID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = tr
		return nil
	}, db.WithMetricName("agent_cancel_turn"))
	return out, err
}

// IsTurnCancelRequested checks cancel_requested for turnID.
func (s *Store) IsTurnCancelRequested(ctx context.Context, turnID string) (bool, error) {
	var cancelReq int
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		err := conn.QueryRowContext(ctx, `SELECT cancel_requested FROM agent_turns WHERE id = ?`, turnID).Scan(&cancelReq)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}, db.WithMetricName("agent_cancel_check"))
	return cancelReq != 0, err
}

// SetTurnRoundsUsed updates rounds_used fenced by optional lease owner.
func (s *Store) SetTurnRoundsUsed(ctx context.Context, turnID string, roundsUsed int, owner *string) error {
	return s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireOwnerOnConn(ctx, conn, owner, turnID, "", "", s.now()); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE agent_turns SET rounds_used = ? WHERE id = ?`, roundsUsed, turnID)
		return err
	}, db.WithMetricName("agent_rounds_used"))
}

// FinishTurn settles a non-terminal turn into status and updates its assistant message & open search blocks.
func (s *Store) FinishTurn(
	ctx context.Context,
	turnID, status string,
	errorMessage *string,
	roundsUsed *int,
	expiredBefore *string,
	owner *string,
) (*TurnRecord, error) {
	msgStatus, ok := messageStatusForTurn[status]
	if !ok {
		return nil, fmt.Errorf("Unsupported terminal turn status: %s", status)
	}
	nowStr := utils.UTCNow(s.now())
	var out *TurnRecord
	err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		rec, ferr := s.finishTurnOnConn(ctx, conn, turnID, status, errorMessage, roundsUsed, expiredBefore, owner, nowStr, msgStatus)
		out = rec
		return ferr
	}, db.WithMetricName("agent_finish_turn"))
	return out, err
}

// finishTurnOnConn applies one terminal turn status on an open write connection.
// SweepStaleTurns reuses it to interrupt all expired turns inside a single
// transaction instead of opening one write transaction per candidate.
func (s *Store) finishTurnOnConn(
	ctx context.Context,
	conn *sql.Conn,
	turnID, status string,
	errorMessage *string,
	roundsUsed *int,
	expiredBefore *string,
	owner *string,
	nowStr, msgStatus string,
) (*TurnRecord, error) {
	var out *TurnRecord
	cur, err := scanTurnRow(conn.QueryRowContext(ctx, `SELECT `+turnColumnsSQL+` FROM agent_turns WHERE id = ?`, turnID))
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if TerminalTurnStatuses[cur.Status] {
		if expiredBefore == nil {
			out = cur
		}
		return out, nil
	}
	if expiredBefore != nil && (cur.LeaseExpiresAt == nil || *cur.LeaseExpiresAt >= *expiredBefore) {
		return out, nil
	}
	if owner != nil && (cur.LeaseOwner == nil || *cur.LeaseOwner != *owner) {
		out = cur
		return out, nil
	}
	if _, err := conn.ExecContext(
		ctx,
		`UPDATE agent_turns SET status = ?, error_message = ?, finished_at = ?, lease_owner = NULL, rounds_used = COALESCE(?, rounds_used) WHERE id = ?`,
		status, errorMessage, nowStr, roundsUsed, turnID,
	); err != nil {
		return nil, err
	}
	if cur.AssistantMessageID != "" {
		var blocksJSON sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT blocks_json FROM agent_messages WHERE id = ?`, cur.AssistantMessageID).Scan(&blocksJSON); err == nil {
			var blocks []map[string]any
			if json.Unmarshal([]byte(blocksJSON.String), &blocks) == nil && len(blocks) > 0 {
				changed := false
				for _, blk := range blocks {
					if t, _ := blk["type"].(string); t == "search" {
						st, _ := blk["status"].(string)
						if st != "completed" && st != "failed" && st != "cancelled" && st != "interrupted" {
							if status != "completed" {
								blk["status"] = status
							} else {
								blk["status"] = "interrupted"
							}
							changed = true
						}
					}
				}
				if changed {
					if rawB, merr := utils.MarshalNoEscapeHTML(blocks); merr == nil {
						_, _ = conn.ExecContext(ctx, `UPDATE agent_messages SET blocks_json = ? WHERE id = ?`, string(rawB), cur.AssistantMessageID)
					}
				}
			}
		}
		if _, err := conn.ExecContext(
			ctx,
			`UPDATE agent_messages SET status = ?, updated_at = ? WHERE id = ?`,
			msgStatus, nowStr, cur.AssistantMessageID,
		); err != nil {
			return nil, err
		}
	}
	settled, err := scanTurnRow(conn.QueryRowContext(ctx, `SELECT `+turnColumnsSQL+` FROM agent_turns WHERE id = ?`, turnID))
	if err != nil {
		return nil, err
	}
	out = settled

	return out, nil
}

// SweepStaleTurns interrupts active turns whose execution lease expired (read-first so idle checks stay lock-free).
func (s *Store) SweepStaleTurns(ctx context.Context) ([]*TurnRecord, error) {
	nowStr := utils.UTCNow(s.now())
	var candidateIDs []string
	if err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			`SELECT id FROM agent_turns WHERE status IN ('queued', 'running') AND lease_expires_at IS NOT NULL AND lease_expires_at < ? LIMIT 100`,
			nowStr,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			candidateIDs = append(candidateIDs, id)
		}
		return rows.Err()
	}, db.WithMetricName("agent_sweep_stale_scan")); err != nil {
		return nil, err
	}

	if len(candidateIDs) == 0 {
		return nil, nil
	}
	var interrupted []*TurnRecord
	msg := "The turn was interrupted before it finished."
	// One write transaction for the whole batch: the previous shape opened (and
	// paid WAL commit for) up to 100 serial write transactions per sweep.
	if err := s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		interrupted = interrupted[:0]
		for _, id := range candidateIDs {
			tr, ferr := s.finishTurnOnConn(ctx, conn, id, "interrupted", &msg, nil, &nowStr, nil, nowStr, messageStatusForTurn["interrupted"])
			if ferr != nil {
				return ferr
			}
			if tr != nil {
				interrupted = append(interrupted, tr)
			}
		}
		return nil
	}, db.WithMetricName("agent_sweep_stale_turns")); err != nil {
		return nil, err
	}
	return interrupted, nil
}
