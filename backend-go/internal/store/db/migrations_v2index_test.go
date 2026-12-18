package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// indexExists reports whether the named index is present in sqlite_master.
func indexExists(t *testing.T, ctx context.Context, d *DB, name string) bool {
	t.Helper()
	var n int
	err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&n)
	})
	if err != nil {
		t.Fatalf("indexExists(%s): %v", name, err)
	}
	return n > 0
}

// TestEnsureSchemaCollectionItemsOrderV2Index guards the dbopt 02 migration
// lifecycle in replace mode: the covering v2 index must exist on a fresh
// database while the superseded idx_gallery_collection_items_order is absent,
// stay a single idempotent index across repeated startups, and an old database
// that still carries the old index must be converged to v2-only on upgrade.
func TestEnsureSchemaCollectionItemsOrderV2Index(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "data", "app.sqlite3")
	cfgStore := newTestConfigStore(t, dbPath)
	d, err := Open(cfgStore, nil, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()

	const v2 = "idx_gallery_collection_items_order_v2"
	const old = "idx_gallery_collection_items_order"

	// 1. Fresh database: v2 present after EnsureSchema, old index replaced (absent).
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema (fresh): %v", err)
	}
	if !indexExists(t, ctx, d, v2) {
		t.Fatalf("fresh DB missing %s", v2)
	}
	if indexExists(t, ctx, d, old) {
		t.Fatalf("fresh DB still has replaced %s (replace mode)", old)
	}

	// 2. Repeated startup: idempotent, still exactly one v2 index, old still absent.
	for i := 0; i < 3; i++ {
		if err := d.EnsureSchema(ctx); err != nil {
			t.Fatalf("EnsureSchema (repeat %d): %v", i, err)
		}
	}
	var cnt int
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, v2).Scan(&cnt)
	}); err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("expected exactly one %s after repeated startups, got %d", v2, cnt)
	}
	if indexExists(t, ctx, d, old) {
		t.Fatalf("repeated startups resurrected replaced %s", old)
	}

	// 3. Old-database upgrade: simulate a pre-02 database that still carries the
	// old index (and lacks v2), then re-run EnsureSchema and require convergence
	// to v2-only (old dropped, v2 created).
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DROP INDEX IF EXISTS `+v2); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS idx_gallery_collection_items_order
				ON gallery_collection_items(collection_id, position)`)
		return err
	}); err != nil {
		t.Fatalf("simulate pre-02 db: %v", err)
	}
	if !indexExists(t, ctx, d, old) || indexExists(t, ctx, d, v2) {
		t.Fatalf("pre-02 simulation wrong: old=%v v2=%v", indexExists(t, ctx, d, old), indexExists(t, ctx, d, v2))
	}
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema (upgrade): %v", err)
	}
	if !indexExists(t, ctx, d, v2) {
		t.Fatalf("old-database upgrade did not create %s", v2)
	}
	if indexExists(t, ctx, d, old) {
		t.Fatalf("old-database upgrade did not drop replaced %s", old)
	}

	// 4. The index must be usable by the target ordering queries: the detail
	// ID list should be served by the covering v2 index with no temp sort.
	var plan string
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `EXPLAIN QUERY PLAN
			SELECT items.image_id FROM gallery_collection_items AS items
			WHERE items.collection_id = 'c'
			ORDER BY items.position IS NULL, items.position ASC, items.added_at ASC, items.image_id ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				return err
			}
			details = append(details, detail)
		}
		plan = strings.Join(details, " | ")
		return rows.Err()
	}); err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(plan, v2) {
		t.Fatalf("detail query not using %s: %s", v2, plan)
	}
	if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("detail query still uses temp sort: %s", plan)
	}
}
