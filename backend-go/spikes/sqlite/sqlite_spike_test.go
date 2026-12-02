package sqlite_spike

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func TestSQLiteFTS5AndQueryPlans(t *testing.T) {
	t.Parallel()

	workdir := t.TempDir()
	dbPath := filepath.Join(workdir, "app.sqlite3")
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return workdir, true
		case "DATABASE_FILE":
			return dbPath, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	d, err := db.Open(config.NewStore(cfg), observability.NewMetricsStore(64), slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	ctx := context.Background()
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		for i := 1; i <= 50; i++ {
			if _, err := conn.ExecContext(ctx,
				`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, model, api_path, api_preset_name, sort_seq)
				 VALUES (?, ?, '1024x1024', ?, ?, 'gpt-image-2', '/v1/images/generations', 'Default', ?)`,
				fmt.Sprintf("img-%03d", i),
				fmt.Sprintf("benchmark prompt %d", i),
				fmt.Sprintf("img-%03d.png", i),
				fmt.Sprintf("2026-12-01T00:00:%02d", i%60),
				i,
			); err != nil {
				return err
			}
		}
		_, err := conn.ExecContext(ctx,
			`INSERT INTO gallery_page_anchors (query_key, page_size, page, sort_seq, image_id, created_at, updated_at, gallery_version)
			 VALUES ('k1', 20, 2, 30, 'img-030', '2026-12-01T00:00:00', '2026-12-01T00:00:00', 0)`,
		)
		return err
	}); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	if !d.FTSAvailable() {
		t.Fatal("expected FTS5 to be available")
	}

	err = d.Read(ctx, func(conn *sql.Conn) error {
		var ftsCount int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM gallery_entries_fts WHERE gallery_entries_fts MATCH '"benchmark prompt 4"'`).Scan(&ftsCount); err != nil {
			return err
		}
		if ftsCount == 0 {
			return fmt.Errorf("expected FTS5 matches > 0")
		}

		queries := []struct {
			name   string
			sql    string
			params []any
			want   string
		}{
			{
				name: "keyset_first_page",
				sql:  `SELECT id, sort_seq FROM gallery_entries ORDER BY sort_seq DESC, id DESC LIMIT 10`,
				want: "idx_gallery_entries_sort_seq_id",
			},
			{
				name:   "keyset_seek",
				sql:    `SELECT id, sort_seq FROM gallery_entries WHERE (sort_seq < ? OR (sort_seq = ? AND id < ?)) ORDER BY sort_seq DESC, id DESC LIMIT 10`,
				params: []any{35, 35, "img-035"},
				want:   "idx_gallery_entries_sort_seq_id",
			},
			{
				name:   "filtered_model",
				sql:    `SELECT id, sort_seq FROM gallery_entries WHERE model = ? ORDER BY sort_seq DESC, id DESC LIMIT 10`,
				params: []any{"gpt-image-2"},
				want:   "idx_gallery_entries_model_sort_seq_id",
			},
			{
				name: "fts_match",
				sql:  `SELECT g.id, g.sort_seq FROM gallery_entries g JOIN gallery_entries_fts f ON f.rowid = g.rowid WHERE f.gallery_entries_fts MATCH '"benchmark prompt 4"' ORDER BY g.sort_seq DESC, g.id DESC LIMIT 10`,
				want: "VIRTUAL TABLE INDEX",
			},
			{
				name: "anchor_lookup",
				sql:  `SELECT sort_seq, image_id, gallery_version FROM gallery_page_anchors WHERE query_key = 'k1' AND page_size = 20 AND gallery_version = 0 AND page <= 2 ORDER BY page DESC LIMIT 1`,
				want: "idx_gallery_page_anchors_lookup",
			},
		}
		for _, q := range queries {
			rows, err := conn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q.sql, q.params...)
			if err != nil {
				return err
			}
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					_ = rows.Close()
					return err
				}
				details = append(details, detail)
			}
			_ = rows.Close()
			joined := strings.Join(details, " | ")
			if !strings.Contains(joined, q.want) {
				return fmt.Errorf("%s plan %q missing %s", q.name, joined, q.want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("query plans: %v", err)
	}

	// Write + FTS5 trigger roundtrip
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, model, api_path, api_preset_name, sort_seq)
			 VALUES ('go-roundtrip-1', 'go roundtrip vector image', '1024x1024', 'go-roundtrip-1.png', '2026-12-01T12:00:00', 'gpt-image-2', '/v1/images/generations', 'Default', 10001)`,
		)
		return err
	}); err != nil {
		t.Fatalf("insert roundtrip row: %v", err)
	}

	var foundID string
	err = d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx,
			`SELECT g.id FROM gallery_entries g JOIN gallery_entries_fts f ON f.rowid = g.rowid WHERE f.gallery_entries_fts MATCH '"roundtrip vector"'`,
		).Scan(&foundID)
	})
	if err != nil || foundID != "go-roundtrip-1" {
		t.Fatalf("FTS5 roundtrip lookup got (%q, %v)", foundID, err)
	}
}
