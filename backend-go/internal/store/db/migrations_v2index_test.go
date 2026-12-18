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
// lifecycle: the covering index must exist on a fresh database, be recreated
// on an old-database upgrade that lacks it, and remain a single idempotent
// index across repeated startups. It coexists with the older order index.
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

	// 1. Fresh database: index present after EnsureSchema, old index kept.
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema (fresh): %v", err)
	}
	if !indexExists(t, ctx, d, v2) {
		t.Fatalf("fresh DB missing %s", v2)
	}
	if !indexExists(t, ctx, d, old) {
		t.Fatalf("fresh DB missing coexisting %s", old)
	}

	// 2. Repeated startup: idempotent, still exactly one v2 index.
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

	// 3. Old-database upgrade: drop the index to simulate a pre-02 database,
	// then re-run EnsureSchema and require it to be recreated.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DROP INDEX IF EXISTS `+v2)
		return err
	}); err != nil {
		t.Fatalf("drop v2: %v", err)
	}
	if indexExists(t, ctx, d, v2) {
		t.Fatalf("v2 still present after drop")
	}
	if err := d.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema (upgrade): %v", err)
	}
	if !indexExists(t, ctx, d, v2) {
		t.Fatalf("old-database upgrade did not recreate %s", v2)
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
