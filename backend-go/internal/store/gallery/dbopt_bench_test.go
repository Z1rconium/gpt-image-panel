package gallery

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/storetest"
)

// dboptScales returns the gallery row counts to benchmark, from DBOPT_SCALE
// (comma-separated). The default is the 20k reproduction scenario from
// plan/db-optimization-2026-12-18.md; 10000/100000/500000 cover the B0 matrix.
func dboptScales() []int {
	raw := strings.TrimSpace(os.Getenv("DBOPT_SCALE"))
	if raw == "" {
		return []int{20000}
	}
	var out []int
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []int{20000}
	}
	return out
}

// dboptGallerySpec builds the deterministic snapshot for a given row count.
// Collections scale with rows (>=20, <=500) at 1000 items each, plus one huge
// collection and one empty collection, mirroring the B0 reproduction scene.
func dboptGallerySpec(rows int) storetest.GallerySpec {
	collections := rows / 1000
	if collections < 20 {
		collections = 20
	}
	if collections > 500 {
		collections = 500
	}
	huge := rows / 10
	if huge > 50000 {
		huge = 50000
	}
	return storetest.GallerySpec{
		Rows:               rows,
		Collections:        collections,
		CollectionSize:     1000,
		HugeCollectionSize: huge,
		EmptyCollections:   1,
	}
}

// seedDboptGallery opens an independent temp DB and fills it with the
// deterministic snapshot for rows. Seeding is never timed.
func seedDboptGallery(b *testing.B, rows int) (*Store, *db.DB) {
	b.Helper()
	d := storetest.OpenTempDB(b)
	if err := storetest.SeedGallery(context.Background(), d, dboptGallerySpec(rows)); err != nil {
		b.Fatalf("SeedGallery(%d): %v", rows, err)
	}
	return NewStore(d), d
}

// BenchmarkDboptCollectionsList covers plan item 01: the gallery collection
// list whose per-collection cover subqueries the candidate merges into one
// LEFT JOIN.
func BenchmarkDboptCollectionsList(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			s, _ := seedDboptGallery(b, rows)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.ListGalleryCollections(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDboptCollectionGet covers plan item 01 for the single-collection
// read path (detail + write-after-read), guarding against regressions there.
func BenchmarkDboptCollectionGet(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			s, _ := seedDboptGallery(b, rows)
			spec := dboptGallerySpec(rows)
			id := storetest.CollectionID(0, spec)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.GetGalleryCollection(ctx, id); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDboptCollectionReferenceIDs covers plan item 02: the ordered
// reference-image ID list whose ORDER BY the v2 index should serve without a
// temporary sort.
func BenchmarkDboptCollectionReferenceIDs(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			_, d := seedDboptGallery(b, rows)
			spec := dboptGallerySpec(rows)
			// Use the huge collection so the sort cost is visible.
			colID := storetest.CollectionID(-1, spec)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				err := d.Read(ctx, func(conn *sql.Conn) error {
					_, err := ListCollectionReferenceImageIDsOnConn(ctx, conn, colID)
					return err
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDboptCollectionReferenceEntries covers plan item 02 for the
// detail ID-list query inside ListCollectionReferenceEntries.
func BenchmarkDboptCollectionReferenceEntries(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			s, _ := seedDboptGallery(b, rows)
			spec := dboptGallerySpec(rows)
			colID := storetest.CollectionID(-1, spec)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.ListCollectionReferenceEntries(ctx, colID); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDboptCollectionExport covers plan item 02 for the full-export
// ordered member scan.
func BenchmarkDboptCollectionExport(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			s, _ := seedDboptGallery(b, rows)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.ExportGalleryCollections(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDboptGalleryStats covers plan item 04: the three unfiltered
// aggregation shapes (count, totalBytes, both) that loadGalleryStats runs on
// a cache miss. Measured directly on a connection to isolate aggregation
// cost from the business cache.
func BenchmarkDboptGalleryStats(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			_, d := seedDboptGallery(b, rows)
			queries := map[string]string{
				"count":      `SELECT COUNT(*) FROM gallery_entries`,
				"totalBytes": `SELECT COALESCE(SUM(bytes), 0) FROM (SELECT filename, MAX(bytes) AS bytes FROM gallery_entries WHERE bytes IS NOT NULL GROUP BY filename)`,
				"both": `SELECT COALESCE(SUM(cnt), 0), COALESCE(SUM(mx), 0) FROM (
				   SELECT filename, COUNT(*) AS cnt, MAX(bytes) AS mx FROM gallery_entries GROUP BY filename)`,
			}
			for name, q := range queries {
				b.Run(name, func(b *testing.B) {
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						err := d.Read(ctx, func(conn *sql.Conn) error {
							rows, err := conn.QueryContext(ctx, q)
							if err != nil {
								return err
							}
							defer func() { _ = rows.Close() }()
							for rows.Next() {
								var a, bb int64
								if name == "count" || name == "totalBytes" {
									if err := rows.Scan(&a); err != nil {
										return err
									}
								} else if err := rows.Scan(&a, &bb); err != nil {
									return err
								}
							}
							return rows.Err()
						})
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// BenchmarkDboptGalleryStatsReload covers plan item 04 end to end: the first
// GetGalleryPage read after a stats-cache invalidation. Each iteration uses a
// fresh Store (empty caches) over the same seeded DB, forcing the stats
// cache-miss reload path that item 04 optimizes. Page 1 keeps the row read
// small so the stats aggregation dominates.
func BenchmarkDboptGalleryStatsReload(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			_, d := seedDboptGallery(b, rows)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				fresh := NewStore(d) // empty caches -> stats cache miss
				if _, err := fresh.GetGalleryPage(ctx, PageOptions{
					Page: 1, PageSize: 20, IncludeCounts: true, IncludeTotalBytes: true,
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDboptGalleryPageColdDeep covers plan item 05's primary metric: the
// FIRST deep jump with no usable anchor (anchor miss). Each iteration clears
// gallery_page_anchors outside the timed region, forcing the cold seed-probe
// path that item 05 narrows to a covering-index probe.
func BenchmarkDboptGalleryPageColdDeep(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			s, d := seedDboptGallery(b, rows)
			const pageSize = 100
			deep := (rows / pageSize) * 9 / 10
			if deep < 1 {
				deep = 1
			}
			clearAnchors := func() {
				if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
					_, err := conn.ExecContext(ctx, `DELETE FROM gallery_page_anchors`)
					return err
				}); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				clearAnchors()
				b.StartTimer()
				if _, err := s.GetGalleryPage(ctx, PageOptions{Page: deep, PageSize: pageSize, IncludeCounts: true}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDboptGalleryPage covers plan item 05: first page vs deep pages
// (50%, 90%, last) with counts, separating anchor hit from anchor miss by
// warming anchors on a first pass.
func BenchmarkDboptGalleryPage(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			s, _ := seedDboptGallery(b, rows)
			const pageSize = 100
			totalPages := rows / pageSize
			pages := map[string]int{
				"first":  1,
				"middle": totalPages / 2,
				"deep":   totalPages * 9 / 10,
				"last":   totalPages,
			}
			for name, page := range pages {
				if page < 1 {
					page = 1
				}
				b.Run(name, func(b *testing.B) {
					// Warm the anchor for this page so the measured loop hits
					// the anchored path; a separate cold variant below measures
					// the first-touch cost.
					if _, err := s.GetGalleryPage(ctx, PageOptions{Page: page, PageSize: pageSize, IncludeCounts: true}); err != nil {
						b.Fatal(err)
					}
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if _, err := s.GetGalleryPage(ctx, PageOptions{Page: page, PageSize: pageSize, IncludeCounts: true}); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// BenchmarkDboptCollectionItemWrites covers the dbopt 02 write cost on the
// production pooled path: a mixed batch of collection-item inserts, position
// updates and deletes through db.WriteTx. A/B this benchmark between the
// coexist and replace commits to isolate the index-maintenance cost of the
// old ordering index versus the v2 covering index.
func BenchmarkDboptCollectionItemWrites(b *testing.B) {
	ctx := context.Background()
	for _, rows := range dboptScales() {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			_, d := seedDboptGallery(b, rows)
			spec := dboptGallerySpec(rows)
			colID := storetest.CollectionID(1, spec)
			var counter atomic.Int64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				base := counter.Add(1) * 30
				err := d.WriteTx(ctx, func(conn *sql.Conn) error {
					for k := 0; k < 10; k++ {
						img := storetest.ImageID(int((base + int64(k)) % int64(rows)))
						if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO gallery_collection_items (collection_id, image_id, added_at, position) VALUES (?, ?, '2026-05-18T12:00:00+00:00', ?)`, colID, img, k); err != nil {
							return err
						}
					}
					for k := 0; k < 10; k++ {
						img := storetest.ImageID(int((base + int64(k)) % int64(rows)))
						if _, err := conn.ExecContext(ctx, `UPDATE gallery_collection_items SET position = ? WHERE collection_id = ? AND image_id = ?`, k, colID, img); err != nil {
							return err
						}
					}
					for k := 0; k < 10; k++ {
						img := storetest.ImageID(int((base + int64(k)) % int64(rows)))
						if _, err := conn.ExecContext(ctx, `DELETE FROM gallery_collection_items WHERE collection_id = ? AND image_id = ?`, colID, img); err != nil {
							return err
						}
					}
					return nil
				}, db.WithMetricName("bench_collection_item_writes"))
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
