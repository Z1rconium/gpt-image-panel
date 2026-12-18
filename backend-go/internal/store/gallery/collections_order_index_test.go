package gallery

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/storetest"
)

// Index DDL for explicit index-state control in the dbopt 02 evaluation.
// The shipped schema (replace mode) converges to v2-only via EnsureSchema, so
// this test sets index state explicitly on fresh connections rather than
// relying on the base schema.
const (
	collectionItemsOrderV2IndexSQL  = `CREATE INDEX IF NOT EXISTS idx_gallery_collection_items_order_v2 ON gallery_collection_items(collection_id, (position IS NULL), position, added_at, image_id)`
	collectionItemsOrderOldIndexSQL = `CREATE INDEX IF NOT EXISTS idx_gallery_collection_items_order ON gallery_collection_items(collection_id, position)`
	dropCollectionItemsOrderV2SQL   = `DROP INDEX IF EXISTS idx_gallery_collection_items_order_v2`
	dropCollectionItemsOrderOldSQL  = `DROP INDEX IF EXISTS idx_gallery_collection_items_order`
)

// The three target queries of plan item 02, parameterized by collection.
const (
	refIDsQuery = `SELECT e.id, e.output_format, e.filename
		 FROM gallery_collection_items AS i
		 JOIN gallery_entries AS e ON e.id = i.image_id
		 WHERE i.collection_id = ?
		 ORDER BY i.position IS NULL, i.position ASC, i.added_at ASC, i.image_id ASC`
	detailIDsQuery = `SELECT items.image_id
		 FROM gallery_collection_items AS items
		 WHERE items.collection_id = ?
		 ORDER BY items.position IS NULL, items.position ASC, items.added_at ASC, items.image_id ASC`
	exportQuery = `SELECT collection_id, image_id FROM gallery_collection_items
		 ORDER BY collection_id, position IS NULL, position, added_at, image_id`
)

// queryAllStrings runs q on a fresh single connection and returns every row as
// a pipe-joined string, so result-equivalence can be compared exactly.
func queryAllStrings(t *testing.T, raw *sql.DB, ctx context.Context, q string, args ...any) []string {
	t.Helper()
	rows, err := raw.QueryContext(ctx, q, args...)
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan: %v", err)
		}
		var sb strings.Builder
		for i, v := range vals {
			if i > 0 {
				sb.WriteString("|")
			}
			switch val := v.(type) {
			case nil:
				sb.WriteString("NULL")
			case []byte:
				sb.Write(val)
			default:
				fmt.Fprintf(&sb, "%v", val)
			}
		}
		out = append(out, sb.String())
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// explainFresh returns the EXPLAIN QUERY PLAN detail lines on a fresh single
// connection, so the plan always reflects the current schema (the pooled
// *db.DB can serve stale plans from its prepared-statement cache after a
// mid-test index change).
func explainFresh(t *testing.T, raw *sql.DB, ctx context.Context, q string, args ...any) string {
	t.Helper()
	rows, err := raw.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", q, err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("explain scan: %v", err)
		}
		details = append(details, detail)
	}
	return strings.Join(details, " | ")
}

// TestCollectionItemsOrderV2Index verifies the shipped dbopt 02 covering index
// on a scratch copy: all three target queries must return identical results
// with the v2 index versus without any ordering index, and must be served by
// the v2 covering index with no temporary sort. Index state is set explicitly
// on fresh single connections so the test is independent of the base schema.
// DBOPT_MEASURE=true adds interleaved read/write timings (no-index vs v2).
func TestCollectionItemsOrderV2Index(t *testing.T) {
	ctx := context.Background()
	pooled := storetest.OpenTempDB(t)
	spec := storetest.GallerySpec{Rows: 20000, Collections: 20, CollectionSize: 1000, HugeCollectionSize: 4000, EmptyCollections: 1}
	if err := storetest.SeedGallery(ctx, pooled, spec); err != nil {
		t.Fatalf("seed: %v", err)
	}
	path := pooled.DatabaseFile()
	hugeID := storetest.CollectionID(-1, spec)
	regularID := storetest.CollectionID(0, spec)

	// fresh opens a brand-new single connection with the statement cache
	// disabled, so plans/timings always reflect the current schema.
	fresh := func() *sql.DB {
		raw, err := sql.Open("sqlite3", path+"?_stmt_cache_size=0")
		if err != nil {
			t.Fatalf("open fresh: %v", err)
		}
		raw.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = raw.Close() })
		return raw
	}
	execDDL := func(raw *sql.DB, stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := raw.ExecContext(ctx, s); err != nil {
				t.Fatalf("ddl %q: %v", s, err)
			}
		}
	}

	// --- correctness: result equivalence with vs without the ordering index ---
	noIdx := fresh()
	execDDL(noIdx, dropCollectionItemsOrderV2SQL, dropCollectionItemsOrderOldSQL)
	beforeRef := queryAllStrings(t, noIdx, ctx, refIDsQuery, hugeID)
	beforeDetail := queryAllStrings(t, noIdx, ctx, detailIDsQuery, hugeID)
	beforeExport := queryAllStrings(t, noIdx, ctx, exportQuery)
	t.Logf("plan WITHOUT ordering index (detail): %s", explainFresh(t, noIdx, ctx, detailIDsQuery, hugeID))

	withV2 := fresh()
	// Shipped replace-mode state: v2 present, old index absent.
	execDDL(withV2, collectionItemsOrderV2IndexSQL, dropCollectionItemsOrderOldSQL)
	afterRef := queryAllStrings(t, withV2, ctx, refIDsQuery, hugeID)
	afterDetail := queryAllStrings(t, withV2, ctx, detailIDsQuery, hugeID)
	afterExport := queryAllStrings(t, withV2, ctx, exportQuery)
	planDetail := explainFresh(t, withV2, ctx, detailIDsQuery, hugeID)
	planRef := explainFresh(t, withV2, ctx, refIDsQuery, hugeID)
	planExport := explainFresh(t, withV2, ctx, exportQuery)
	t.Logf("plan WITH v2 (detail): %s", planDetail)
	t.Logf("plan WITH v2 (refIDs): %s", planRef)
	t.Logf("plan WITH v2 (export): %s", planExport)

	if !reflect.DeepEqual(beforeRef, afterRef) {
		t.Fatalf("refIDs result changed with v2 index (len %d vs %d)", len(beforeRef), len(afterRef))
	}
	if !reflect.DeepEqual(beforeDetail, afterDetail) {
		t.Fatalf("detailIDs result changed with v2 index")
	}
	if !reflect.DeepEqual(beforeExport, afterExport) {
		t.Fatalf("export result changed with v2 index (len %d vs %d)", len(beforeExport), len(afterExport))
	}

	// With the old index dropped (replace mode) the planner must serve all
	// three ordering queries from the v2 covering index with no temp sort.
	for name, plan := range map[string]string{"detail": planDetail, "refIDs": planRef, "export": planExport} {
		if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			t.Errorf("%s still uses a temp B-tree for ORDER BY with v2: %s", name, plan)
		}
		if !strings.Contains(plan, "idx_gallery_collection_items_order_v2") {
			t.Errorf("%s query does not use the v2 index: %s", name, plan)
		}
	}

	// A regular (small) collection must also return rows.
	if got := queryAllStrings(t, withV2, ctx, detailIDsQuery, regularID); len(got) == 0 {
		t.Fatalf("regular collection detail returned no rows")
	}

	if os.Getenv("DBOPT_MEASURE") != "true" {
		return
	}

	// --- measurement: old index vs v2 (the replace-mode comparison) ---
	// Replace mode swaps the old (collection_id, position) index for the v2
	// covering index one-for-one, so the meaningful comparison is old-vs-v2
	// (both carry exactly one ordering index), not no-index-vs-v2. Each state
	// is set up explicitly on its own seeded copy and measured through fresh
	// single connections, interleaved, so cache state is identical.
	type scenario struct {
		name  string
		setup []string
	}
	scenarios := []scenario{
		{"old", []string{collectionItemsOrderOldIndexSQL, dropCollectionItemsOrderV2SQL}},
		{"v2", []string{collectionItemsOrderV2IndexSQL, dropCollectionItemsOrderOldSQL}},
	}
	newScenarioDB := func(sc scenario) *sql.DB {
		p := storetest.OpenTempDB(t)
		if err := storetest.SeedGallery(ctx, p, spec); err != nil {
			t.Fatalf("seed %s: %v", sc.name, err)
		}
		pPath := p.DatabaseFile()
		_ = p.Close()
		raw, err := sql.Open("sqlite3", pPath+"?_stmt_cache_size=0")
		if err != nil {
			t.Fatalf("open %s: %v", sc.name, err)
		}
		raw.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = raw.Close() })
		execDDL(raw, sc.setup...)
		return raw
	}
	dbs := map[string]*sql.DB{}
	for _, sc := range scenarios {
		dbs[sc.name] = newScenarioDB(sc)
	}

	drain := func(raw *sql.DB, q string, args ...any) error {
		rows, err := raw.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		cols, err := rows.Columns()
		if err != nil {
			return err
		}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	measureRead := func(qname, q string, arg string) {
		args := []any{}
		if arg != "" {
			args = append(args, arg)
		}
		samples := map[string][]float64{}
		for warm := 0; warm < 2; warm++ {
			for _, sc := range scenarios {
				if err := drain(dbs[sc.name], q, args...); err != nil {
					t.Fatalf("warm %s/%s: %v", qname, sc.name, err)
				}
			}
		}
		for i := 0; i < 11; i++ {
			for _, sc := range scenarios {
				start := time.Now()
				if err := drain(dbs[sc.name], q, args...); err != nil {
					t.Fatalf("measure %s/%s: %v", qname, sc.name, err)
				}
				samples[sc.name] = append(samples[sc.name], float64(time.Since(start).Nanoseconds())/1e6)
			}
		}
		med := map[string]float64{}
		for _, sc := range scenarios {
			s := samples[sc.name]
			sort.Float64s(s)
			med[sc.name] = s[len(s)/2]
		}
		t.Logf("MEASURE read %-9s old=%.3fms v2=%.3fms | v2 %+.1f%%",
			qname, med["old"], med["v2"], 100*(med["v2"]-med["old"])/med["old"])
	}
	measureRead("detailIDs", detailIDsQuery, hugeID)
	measureRead("refIDs", refIDsQuery, hugeID)
	measureRead("export", exportQuery, "")

	// Write cost (add+reorder+delete 50 items) on fresh connections, old vs v2.
	// Replace mode should be ~write-neutral (one ordering index swapped for another).
	writeOnce := func(raw *sql.DB, n int64) error {
		colID := storetest.CollectionID(1, spec)
		base := n * 50
		tx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for k := 0; k < 50; k++ {
			img := storetest.ImageID(int((base + int64(k)) % int64(spec.Rows)))
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO gallery_collection_items (collection_id, image_id, added_at, position) VALUES (?, ?, '2026-05-18T12:00:00+00:00', ?)`, colID, img, k); err != nil {
				return err
			}
		}
		for k := 0; k < 50; k++ {
			img := storetest.ImageID(int((base + int64(k)) % int64(spec.Rows)))
			if _, err := tx.ExecContext(ctx, `UPDATE gallery_collection_items SET position = ? WHERE collection_id = ? AND image_id = ?`, k, colID, img); err != nil {
				return err
			}
		}
		for k := 0; k < 50; k++ {
			img := storetest.ImageID(int((base + int64(k)) % int64(spec.Rows)))
			if _, err := tx.ExecContext(ctx, `DELETE FROM gallery_collection_items WHERE collection_id = ? AND image_id = ?`, colID, img); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	writeSamples := map[string][]float64{}
	var wc int64
	for warm := 0; warm < 2; warm++ {
		for _, sc := range scenarios {
			wc++
			if err := writeOnce(dbs[sc.name], wc); err != nil {
				t.Fatalf("warm write %s: %v", sc.name, err)
			}
		}
	}
	for i := 0; i < 11; i++ {
		for _, sc := range scenarios {
			wc++
			start := time.Now()
			if err := writeOnce(dbs[sc.name], wc); err != nil {
				t.Fatalf("measure write %s: %v", sc.name, err)
			}
			writeSamples[sc.name] = append(writeSamples[sc.name], float64(time.Since(start).Nanoseconds())/1e6)
		}
	}
	wmed := map[string]float64{}
	for _, sc := range scenarios {
		s := writeSamples[sc.name]
		sort.Float64s(s)
		wmed[sc.name] = s[len(s)/2]
	}
	t.Logf("MEASURE write     old=%.3fms v2=%.3fms | v2 %+.1f%%",
		wmed["old"], wmed["v2"], 100*(wmed["v2"]-wmed["old"])/wmed["old"])
}
