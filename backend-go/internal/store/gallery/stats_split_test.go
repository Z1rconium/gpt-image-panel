package gallery

import (
	"context"
	"database/sql"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/storetest"
)

// combinedBothSQL is the current statsKindBoth aggregation (one GROUP BY pass).
const combinedBothSQL = `SELECT COALESCE(SUM(cnt), 0), COALESCE(SUM(mx), 0)
	 FROM (
	   SELECT filename, COUNT(*) AS cnt, MAX(bytes) AS mx
	   FROM gallery_entries
	   GROUP BY filename
	 )`

// runCombinedBoth runs the combined both query, returning (count, totalBytes).
func runCombinedBoth(t *testing.T, d *db.DB, ctx context.Context) (int64, int64) {
	t.Helper()
	var count, totalBytes int64
	err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, combinedBothSQL).Scan(&count, &totalBytes)
	})
	if err != nil {
		t.Fatalf("combined both: %v", err)
	}
	return count, totalBytes
}

// runSplitBoth runs count and totalBytes as two separate covering-index
// queries, returning (count, totalBytes).
func runSplitBoth(t *testing.T, d *db.DB, ctx context.Context) (int64, int64) {
	t.Helper()
	var count, totalBytes int64
	err := d.Read(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`).Scan(&count); err != nil {
			return err
		}
		return scanGalleryTotalBytesRow(ctx, conn, "", nil, &totalBytes)
	})
	if err != nil {
		t.Fatalf("split both: %v", err)
	}
	return count, totalBytes
}

// TestGalleryStatsBothSplitEquivalence verifies plan item 04's candidate: for
// the UNFILTERED stats path, splitting the combined GROUP BY into a COUNT(*)
// plus the totalBytes query returns identical (count, totalBytes) while each
// half uses its own covering index. Filtered stats keep the original SQL.
func TestGalleryStatsBothSplitEquivalence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := storetest.OpenTempDB(t)
	// Seed includes duplicate filenames (~1/50), NULL bytes (~1/13), and a
	// tied sort_seq cluster, so the per-filename MAX/COUNT semantics are
	// exercised against edge distributions.
	if err := storetest.SeedGallery(ctx, d, storetest.GallerySpec{Rows: 20000, Collections: 2, CollectionSize: 10}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cCombined, bCombined := runCombinedBoth(t, d, ctx)
	cSplit, bSplit := runSplitBoth(t, d, ctx)
	if cCombined != cSplit || bCombined != bSplit {
		t.Fatalf("split mismatch: combined=(%d,%d) split=(%d,%d)", cCombined, bCombined, cSplit, bSplit)
	}

	// Cross-check count against a direct COUNT(*) and totalBytes against the
	// independent totalBytes-only path used by statsKindTotalBytes.
	var directCount int64
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`).Scan(&directCount)
	}); err != nil {
		t.Fatal(err)
	}
	if directCount != cCombined {
		t.Fatalf("count mismatch: combined=%d direct=%d", cCombined, directCount)
	}

	if os.Getenv("DBOPT_MEASURE") != "true" {
		return
	}
	// Head-to-head timing at scale, interleaved.
	dBig := storetest.OpenTempDB(t)
	if err := storetest.SeedGallery(ctx, dBig, storetest.GallerySpec{Rows: 100000, Collections: 2, CollectionSize: 10}); err != nil {
		t.Fatalf("seed big: %v", err)
	}
	cb, bb := runCombinedBoth(t, dBig, ctx)
	cs, bs := runSplitBoth(t, dBig, ctx)
	if cb != cs || bb != bs {
		t.Fatalf("big split mismatch: combined=(%d,%d) split=(%d,%d)", cb, bb, cs, bs)
	}
	timeIt := func(fn func()) float64 {
		samples := make([]float64, 0, 11)
		for i := 0; i < 13; i++ {
			start := time.Now()
			fn()
			if i >= 2 {
				samples = append(samples, float64(time.Since(start).Nanoseconds())/1e6)
			}
		}
		sort.Float64s(samples)
		return samples[len(samples)/2]
	}
	var combinedMs, splitMs float64
	for i := 0; i < 11; i++ {
		combinedMs += timeIt(func() { runCombinedBoth(t, dBig, ctx) })
		splitMs += timeIt(func() { runSplitBoth(t, dBig, ctx) })
	}
	combinedMs /= 11
	splitMs /= 11
	t.Logf("MEASURE stats both @100k: combined=%.3fms split=%.3fms delta=%+.1f%%",
		combinedMs, splitMs, 100*(splitMs-combinedMs)/combinedMs)
}
