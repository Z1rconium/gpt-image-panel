package gallery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// ErrGalleryEntryMissing indicates gallery_entries row does not exist.
var ErrGalleryEntryMissing = errors.New("gallery entry not found")

// AIMetadataRecord mirrors one gallery_ai_metadata row.
type AIMetadataRecord struct {
	ImageID      string
	Description  string
	Prompt       string
	AnalysisJSON string
	Model        string
	CreatedAt    *string
	UpdatedAt    *string
}

// GetAIMetadata fetches gallery_ai_metadata for imageID (returns nil, nil if no metadata row).
func (s *Store) GetAIMetadata(ctx context.Context, imageID string) (*AIMetadataRecord, error) {
	var rec AIMetadataRecord
	var found bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var createdAt, updatedAt sql.NullString
		err := conn.QueryRowContext(
			ctx,
			`SELECT image_id, description, prompt, analysis_json, model, created_at, updated_at
			 FROM gallery_ai_metadata WHERE image_id = ?`,
			imageID,
		).Scan(&rec.ImageID, &rec.Description, &rec.Prompt, &rec.AnalysisJSON, &rec.Model, &createdAt, &updatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if createdAt.Valid {
			v := createdAt.String
			rec.CreatedAt = &v
		}
		if updatedAt.Valid {
			v := updatedAt.String
			rec.UpdatedAt = &v
		}
		found = true
		return nil
	}, db.WithMetricName("get_gallery_ai_metadata"))
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return &rec, nil
}

func clampRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// UpsertAIMetadata inserts or updates gallery_ai_metadata preserving created_at.
func (s *Store) UpsertAIMetadata(
	ctx context.Context,
	imageID, description, prompt, analysisJSON, model string,
	now time.Time,
) error {
	nowStr := utils.UTCNow(now)
	desc := clampRunes(strings.TrimSpace(description), 2000)
	prm := clampRunes(strings.TrimSpace(prompt), 32000)
	ana := clampRunes(analysisJSON, 12000)
	if strings.TrimSpace(ana) == "" {
		ana = "{}"
	}
	mdl := strings.TrimSpace(model)

	return s.db.WriteTx(ctx, func(conn *sql.Conn) error {
		var exists int
		if err := conn.QueryRowContext(ctx, `SELECT 1 FROM gallery_entries WHERE id = ? LIMIT 1`, imageID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrGalleryEntryMissing
			}
			return err
		}
		var existingCreated sql.NullString
		err := conn.QueryRowContext(ctx, `SELECT created_at FROM gallery_ai_metadata WHERE image_id = ?`, imageID).Scan(&existingCreated)
		createdAt := nowStr
		if err == nil && existingCreated.Valid && existingCreated.String != "" {
			createdAt = existingCreated.String
		}
		_, err = conn.ExecContext(
			ctx,
			`INSERT INTO gallery_ai_metadata (
				image_id, description, prompt, analysis_json, model, updated_at, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(image_id) DO UPDATE SET
				description = excluded.description,
				prompt = excluded.prompt,
				analysis_json = excluded.analysis_json,
				model = excluded.model,
				updated_at = excluded.updated_at`,
			imageID, desc, prm, ana, mdl, nowStr, createdAt,
		)
		return err
	}, db.WithMetricName("upsert_gallery_ai_metadata"))
}

// SelectionSnapshotBoundary captures the newest (sort_seq, id) matching a gallery filter set.
type SelectionSnapshotBoundary struct {
	SortSeq int64  `json:"sort_seq"`
	ID      string `json:"id"`
}

// SelectionSnapshot holds the snapshot item count and upper boundary.
type SelectionSnapshot struct {
	Count    int                        `json:"count"`
	Boundary *SelectionSnapshotBoundary `json:"boundary"`
}

// GetGallerySelectionSnapshot computes the count and boundary matching filters.
func (s *Store) GetGallerySelectionSnapshot(ctx context.Context, filters *Filters) (SelectionSnapshot, error) {
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	var out SelectionSnapshot
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var id string
		var sortSeq sql.NullInt64
		err := conn.QueryRowContext(
			ctx,
			`SELECT id, sort_seq FROM gallery_entries`+whereSQL+` ORDER BY sort_seq DESC, id DESC LIMIT 1`,
			params...,
		).Scan(&id, &sortSeq)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		b := &SelectionSnapshotBoundary{SortSeq: sortSeq.Int64, ID: id}
		boundedWhere := combineWhere(whereSQL, `(sort_seq < ? OR (sort_seq = ? AND id <= ?))`)
		boundedArgs := append(append([]any{}, params...), b.SortSeq, b.SortSeq, b.ID)
		var count int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`+boundedWhere, boundedArgs...).Scan(&count); err != nil {
			return err
		}
		out = SelectionSnapshot{Count: count, Boundary: b}
		return nil
	}, db.WithMetricName("get_gallery_selection_snapshot"))
	return out, err
}

// GalleryIDRow holds one (id, sort_seq) entry from GetGalleryIDBatch.
type GalleryIDRow struct {
	ID      string `json:"id"`
	SortSeq int64  `json:"sort_seq"`
}

// GetGalleryIDBatch returns a keyset-paginated batch of gallery IDs bounded by optional snapshot & cursor.
func (s *Store) GetGalleryIDBatch(
	ctx context.Context,
	filters *Filters,
	afterSortSeq *int64,
	afterID *string,
	beforeOrAtSortSeq *int64,
	beforeOrAtID *string,
	limit int,
) ([]GalleryIDRow, error) {
	if limit <= 0 {
		limit = 1
	}
	whereSQL, params := BuildGalleryFilterWhere(filters, s.db.FTSAvailable())
	if beforeOrAtSortSeq != nil && beforeOrAtID != nil && *beforeOrAtID != "" {
		whereSQL = combineWhere(whereSQL, `(sort_seq < ? OR (sort_seq = ? AND id <= ?))`)
		params = append(params, *beforeOrAtSortSeq, *beforeOrAtSortSeq, *beforeOrAtID)
	}
	if afterSortSeq != nil && afterID != nil && *afterID != "" {
		whereSQL = combineWhere(whereSQL, `(sort_seq < ? OR (sort_seq = ? AND id < ?))`)
		params = append(params, *afterSortSeq, *afterSortSeq, *afterID)
	}
	query := fmt.Sprintf(`SELECT id, sort_seq FROM gallery_entries%s ORDER BY sort_seq DESC, id DESC LIMIT ?`, whereSQL)
	args := append(append([]any{}, params...), limit)

	var out []GalleryIDRow
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r GalleryIDRow
			var seq sql.NullInt64
			if err := rows.Scan(&r.ID, &seq); err != nil {
				return err
			}
			r.SortSeq = seq.Int64
			if r.ID != "" {
				out = append(out, r)
			}
		}
		return rows.Err()
	}, db.WithMetricName("get_gallery_id_batch"))
	return out, err
}
