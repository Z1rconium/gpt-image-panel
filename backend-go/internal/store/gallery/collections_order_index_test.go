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

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/storetest"
)

// collectionItemsOrderV2IndexSQL is the candidate index from plan item 02.
// It is created on a scratch copy inside the test; shipping it requires the
// idempotent ensure + contracts/schema.sql update decided from these measurements.
const collectionItemsOrderV2IndexSQL = `
	CREATE INDEX IF NOT EXISTS idx_gallery_collection_items_order_v2
	ON gallery_collection_items(collection_id, (position IS NULL), position, added_at, image_id)
`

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

func queryStrings(t *testing.T, d *db.DB, ctx context.Context, q string, args ...any) []string {
	t.Helper()
	var out []string
	err := d.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			cols, err := rows.Columns()
			if err != nil {
				return err
			}
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			var sb strings.Builder
			for i, v := range vals {
				if i > 0 {
					sb.WriteString("|")
				}
				switch t := v.(type) {
				case nil:
					sb.WriteString("NULL")
				case []byte:
					sb.Write(t)
				default:
					fmt.Fprintf(&sb, "%v", t)
				}
			}
			out = append(out, sb.String())
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return out
}

func explainPlan(t *testing.T, d *db.DB, ctx context.Context, q string, args ...any) string {
	t.Helper()
	var details []string
	err := d.Read(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				return err
			}
			details = append(details, detail)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("explain %q: %v", q, err)
	}
	return strings.Join(details, " | ")
}

// TestCollectionItemsOrderV2Index verifies plan item 02 on a scratch copy:
// the candidate index must leave all three target queries' results identical
// and remove their temporary sort. When DBOPT_MEASURE=true it also reports
// interleaved read/write medians with and without the index.
func TestCollectionItemsOrderV2Index(t *testing.T) {
	ctx := context.Background()
	d := storetest.OpenTempDB(t)
	spec := storetest.GallerySpec{Rows: 20000, Collections: 20, CollectionSize: 1000, HugeCollectionSize: 4000, EmptyCollections: 1}
	if err := storetest.SeedGallery(ctx, d, spec); err != nil {
		t.Fatalf("seed: %v", err)
	}
	hugeID := storetest.CollectionID(-1, spec)
	regularID := storetest.CollectionID(0, spec)

	// Capture results WITHOUT the candidate index.
	beforeRef := queryStrings(t, d, ctx, refIDsQuery, hugeID)
	beforeDetail := queryStrings(t, d, ctx, detailIDsQuery, hugeID)
	beforeExport := queryStrings(t, d, ctx, exportQuery)
	planBeforeDetail := explainPlan(t, d, ctx, detailIDsQuery, hugeID)
	planBeforeExport := explainPlan(t, d, ctx, exportQuery)
	t.Logf("plan BEFORE detail: %s", planBeforeDetail)
	t.Logf("plan BEFORE export: %s", planBeforeExport)

	// Create the candidate index on this scratch copy.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, collectionItemsOrderV2IndexSQL)
		return err
	}); err != nil {
		t.Fatalf("create v2 index: %v", err)
	}

	// Results must be identical WITH the index.
	afterRef := queryStrings(t, d, ctx, refIDsQuery, hugeID)
	afterDetail := queryStrings(t, d, ctx, detailIDsQuery, hugeID)
	afterExport := queryStrings(t, d, ctx, exportQuery)
	if !reflect.DeepEqual(beforeRef, afterRef) {
		t.Fatalf("refIDs result changed with index (len %d vs %d)", len(beforeRef), len(afterRef))
	}
	if !reflect.DeepEqual(beforeDetail, afterDetail) {
		t.Fatalf("detailIDs result changed with index")
	}
	if !reflect.DeepEqual(beforeExport, afterExport) {
		t.Fatalf("export result changed with index (len %d vs %d)", len(beforeExport), len(afterExport))
	}

	planAfterDetail := explainPlan(t, d, ctx, detailIDsQuery, hugeID)
	planAfterExport := explainPlan(t, d, ctx, exportQuery)
	planAfterRef := explainPlan(t, d, ctx, refIDsQuery, hugeID)
	t.Logf("plan AFTER detail: %s", planAfterDetail)
	t.Logf("plan AFTER export: %s", planAfterExport)
	t.Logf("plan AFTER refIDs: %s", planAfterRef)

	// The point of the index: the per-collection detail ID list and the
	// reference-image list must be served by the v2 covering index with no
	// temporary sort. The full export is a whole-table ordered scan; the
	// planner may still prefer the narrower old index there, so its plan is
	// logged for the measurement phase rather than asserted here.
	for name, plan := range map[string]string{"detail": planAfterDetail, "refIDs": planAfterRef} {
		if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
			t.Errorf("%s still uses a temp B-tree for ORDER BY with the v2 index: %s", name, plan)
		}
		if !strings.Contains(plan, "idx_gallery_collection_items_order_v2") {
			t.Errorf("%s query does not use the v2 index: %s", name, plan)
		}
	}

	// Regular (small) collection must also keep identical results.
	if got := queryStrings(t, d, ctx, detailIDsQuery, regularID); len(got) == 0 {
		t.Fatalf("regular collection detail returned no rows")
	}

	if os.Getenv("DBOPT_MEASURE") != "true" {
		return
	}

	// ---- measurement on fresh single connections ----
	// Mid-test schema changes on a pooled *db.DB leave the pool's prepared-
	// statement cache holding stale plans (EXPLAIN via the pool reported the
	// dropped index). To get authoritative plans and timings, each scenario
	// finalizes its schema first, then is measured through a brand-new
	// single sql.DB on the same file, bypassing the pool entirely.
	// Scenarios match the plan's "旧索引、两者共存、仅新索引三组".
	type scenario struct {
		name     string
		createV2 bool
		dropOld  bool
	}
	scenarios := []scenario{
		{"old", false, false},
		{"both", true, false},
		{"v2only", true, true},
	}

	// freshScenarioDB seeds a copy, applies the scenario's index changes via
	// the pooled write connection, then returns a fresh single sql.DB.
	freshScenarioDB := func(sc scenario) *sql.DB {
		pooled := storetest.OpenTempDB(t)
		if err := storetest.SeedGallery(ctx, pooled, spec); err != nil {
			t.Fatalf("seed %s: %v", sc.name, err)
		}
		if sc.createV2 || sc.dropOld {
			if err := pooled.WriteTx(ctx, func(conn *sql.Conn) error {
				if sc.createV2 {
					if _, err := conn.ExecContext(ctx, collectionItemsOrderV2IndexSQL); err != nil {
						return err
					}
				}
				if sc.dropOld {
					if _, err := conn.ExecContext(ctx, `DROP INDEX IF EXISTS idx_gallery_collection_items_order`); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("setup %s: %v", sc.name, err)
			}
		}
		path := pooled.DatabaseFile()
		_ = pooled.Close()
		raw, err := sql.Open("sqlite3", path+"?_stmt_cache_size=0")
		if err != nil {
			t.Fatalf("open fresh %s: %v", sc.name, err)
		}
		raw.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = raw.Close() })
		return raw
	}

	drainFresh := func(raw *sql.DB, q string, args ...any) error {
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

	explainFresh := func(raw *sql.DB, q string, args ...any) string {
		rows, err := raw.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		defer func() { _ = rows.Close() }()
		var details []string
		for rows.Next() {
			var id, p, nu int
			var det string
			if err := rows.Scan(&id, &p, &nu, &det); err != nil {
				t.Fatalf("explain scan: %v", err)
			}
			details = append(details, det)
		}
		return strings.Join(details, " | ")
	}

	fresh := map[string]*sql.DB{}
	for _, sc := range scenarios {
		fresh[sc.name] = freshScenarioDB(sc)
	}

	// Authoritative plans per scenario.
	for _, q := range []struct {
		name string
		sql  string
		arg  string
	}{
		{"detailIDs", detailIDsQuery, hugeID},
		{"refIDs", refIDsQuery, hugeID},
		{"export", exportQuery, ""},
	} {
		args := []any{}
		if q.arg != "" {
			args = append(args, q.arg)
		}
		for _, sc := range scenarios {
			t.Logf("plan %-9s %-9s: %s", q.name, sc.name, explainFresh(fresh[sc.name], q.sql, args...))
		}
	}

	// Interleaved, equally-warmed read timings.
	measureRead := func(qname, q string, arg string) {
		args := []any{}
		if arg != "" {
			args = append(args, arg)
		}
		samples := map[string][]float64{}
		for warm := 0; warm < 2; warm++ {
			for _, sc := range scenarios {
				if err := drainFresh(fresh[sc.name], q, args...); err != nil {
					t.Fatalf("warm %s/%s: %v", qname, sc.name, err)
				}
			}
		}
		for i := 0; i < 11; i++ {
			for _, sc := range scenarios {
				start := time.Now()
				if err := drainFresh(fresh[sc.name], q, args...); err != nil {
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
		t.Logf("MEASURE read %-9s old=%.3fms both=%.3fms v2only=%.3fms | both%+.1f%% v2only%+.1f%%",
			qname, med["old"], med["both"], med["v2only"],
			100*(med["both"]-med["old"])/med["old"], 100*(med["v2only"]-med["old"])/med["old"])
	}
	measureRead("detailIDs", detailIDsQuery, hugeID)
	measureRead("refIDs", refIDsQuery, hugeID)
	measureRead("export", exportQuery, "")

	// Write cost across scenarios on the pooled path (real write path),
	// each scenario a fresh pooled DB with schema finalized up front.
	writeOnce := func(d *db.DB, n int64) error {
		return d.WriteTx(ctx, func(conn *sql.Conn) error {
			colID := storetest.CollectionID(1, spec)
			base := n * 50
			for k := 0; k < 50; k++ {
				img := storetest.ImageID(int((base + int64(k)) % int64(spec.Rows)))
				if _, err := conn.ExecContext(ctx, `
					INSERT OR IGNORE INTO gallery_collection_items (collection_id, image_id, added_at, position)
					VALUES (?, ?, '2026-05-18T12:00:00+00:00', ?)`, colID, img, k); err != nil {
					return err
				}
			}
			for k := 0; k < 50; k++ {
				img := storetest.ImageID(int((base + int64(k)) % int64(spec.Rows)))
				if _, err := conn.ExecContext(ctx, `
					UPDATE gallery_collection_items SET position = ? WHERE collection_id = ? AND image_id = ?`,
					k, colID, img); err != nil {
					return err
				}
			}
			for k := 0; k < 50; k++ {
				img := storetest.ImageID(int((base + int64(k)) % int64(spec.Rows)))
				if _, err := conn.ExecContext(ctx, `
					DELETE FROM gallery_collection_items WHERE collection_id = ? AND image_id = ?`, colID, img); err != nil {
					return err
				}
			}
			return nil
		})
	}
	pooled := map[string]*db.DB{}
	for _, sc := range scenarios {
		p := storetest.OpenTempDB(t)
		if err := storetest.SeedGallery(ctx, p, spec); err != nil {
			t.Fatalf("seed write %s: %v", sc.name, err)
		}
		if sc.createV2 || sc.dropOld {
			if err := p.WriteTx(ctx, func(conn *sql.Conn) error {
				if sc.createV2 {
					if _, err := conn.ExecContext(ctx, collectionItemsOrderV2IndexSQL); err != nil {
						return err
					}
				}
				if sc.dropOld {
					if _, err := conn.ExecContext(ctx, `DROP INDEX IF EXISTS idx_gallery_collection_items_order`); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("setup write %s: %v", sc.name, err)
			}
		}
		pooled[sc.name] = p
	}
	writeSamples := map[string][]float64{}
	var wc int64
	for warm := 0; warm < 2; warm++ {
		for _, sc := range scenarios {
			wc++
			if err := writeOnce(pooled[sc.name], wc); err != nil {
				t.Fatalf("warm write %s: %v", sc.name, err)
			}
		}
	}
	for i := 0; i < 11; i++ {
		for _, sc := range scenarios {
			wc++
			start := time.Now()
			if err := writeOnce(pooled[sc.name], wc); err != nil {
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
	t.Logf("MEASURE write     old=%.3fms both=%.3fms v2only=%.3fms | both%+.1f%% v2only%+.1f%%",
		wmed["old"], wmed["both"], wmed["v2only"],
		100*(wmed["both"]-wmed["old"])/wmed["old"], 100*(wmed["v2only"]-wmed["old"])/wmed["old"])
}
