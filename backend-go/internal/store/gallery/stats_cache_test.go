package gallery

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// openGalleryStoreWithMetrics mirrors openTestGalleryStore but also returns the
// metrics store so tests can assert on the underlying stats load counts.
func openGalleryStoreWithMetrics(t *testing.T) (*Store, *db.DB, *observability.MetricsStore) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	imagesDir := filepath.Join(tmp, "images")
	thumbsDir := filepath.Join(imagesDir, "thumbs")
	masksDir := filepath.Join(imagesDir, "masks")
	for _, dir := range []string{imagesDir, thumbsDir, masksDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
		case "IMAGES_DIR":
			return imagesDir, true
		case "THUMBNAILS_DIR":
			return thumbsDir, true
		case "MASKS_DIR":
			return masksDir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	metrics := observability.NewMetricsStore(4096)
	d, err := db.Open(config.NewStore(cfg), metrics, slog.Default())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := d.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := d.HandshakeSchema(context.Background()); err != nil {
		t.Fatalf("HandshakeSchema: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return NewStore(d), d, metrics
}

// statsLoadMetricCount returns the number of underlying merged stats loads
// recorded by the request metrics; one load observes exactly one sample.
func statsLoadMetricCount(metrics *observability.MetricsStore) int {
	return int(metrics.Snapshot().TimingsMs["db.get_gallery_stats"].Count)
}

// seedGalleryStatsRows inserts count rows with distinct prompts so a filtered
// stats query has a stable, non-zero answer.
func seedGalleryStatsRows(t *testing.T, d *db.DB, count int) {
	t.Helper()
	ctx := context.Background()
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(
			ctx,
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, model, bytes, sort_seq)
			 VALUES (?, ?, '1024x1024', ?, '2026-01-01T00:00:00+00:00', 'gpt-image-2', 128, ?)`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("stats-%06d", i)
			if _, err := stmt.ExecContext(ctx, id, fmt.Sprintf("stats subject %d", i), id+".png", i+1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
}

// statsLoadMetricCount returns the number of underlying stats loads recorded
// by the request metrics; each merged load observes exactly one sample.
func TestGalleryStatsConcurrentMissComputesOnce(t *testing.T) {
	s, d, metrics := openGalleryStoreWithMetrics(t)
	ctx := context.Background()
	seedGalleryStatsRows(t, d, 30)

	const waiters = 16
	var wg sync.WaitGroup
	results := make([]int, waiters)
	errs := make([]error, waiters)
	start := make(chan struct{})
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			res, err := s.GetGalleryPage(ctx, PageOptions{
				Page: 1, PageSize: 9,
				Filters:           &Filters{Prompt: "stats subject"},
				IncludeCounts:     true,
				IncludeTotalBytes: true,
			})
			if err != nil {
				errs[idx] = err
				return
			}
			results[idx] = res.Response.Total
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("waiter %d: %v", i, err)
		}
	}
	if loads := statsLoadMetricCount(metrics); loads != 1 {
		t.Fatalf("concurrent same-key misses produced %d stats loads, want 1", loads)
	}
	for i, total := range results {
		if total != 30 {
			t.Fatalf("waiter %d total=%d, want 30", i, total)
		}
	}

	// A follow-up request must be served from the cache without another load.
	if _, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 9,
		Filters:           &Filters{Prompt: "stats subject"},
		IncludeCounts:     true,
		IncludeTotalBytes: true,
	}); err != nil {
		t.Fatalf("cached request: %v", err)
	}
	if loads := statsLoadMetricCount(metrics); loads != 1 {
		t.Fatalf("cached request produced %d stats loads, want 1", loads)
	}
}

func TestGalleryNoMatchCacheIdenticalAndSkipsRescan(t *testing.T) {
	s, d, _ := openGalleryStoreWithMetrics(t)
	ctx := context.Background()
	seedGalleryStatsRows(t, d, 20)

	opts := PageOptions{Page: 1, PageSize: 9, Filters: &Filters{Prompt: "qz"}}
	cold, err := s.GetGalleryPage(ctx, opts)
	if err != nil {
		t.Fatalf("cold no-match search: %v", err)
	}
	if len(cold.Response.Images) != 0 || cold.Response.Total != 0 || cold.Response.HasNext || cold.Response.HasPrev {
		t.Fatalf("cold no-match response unexpected: %+v", cold.Response)
	}
	if cold.TimingsMs["empty_result_cache_hit"] == 1 {
		t.Fatalf("first no-match search must run the scan, got cache hit")
	}

	warm, err := s.GetGalleryPage(ctx, opts)
	if err != nil {
		t.Fatalf("warm no-match search: %v", err)
	}
	if !reflect.DeepEqual(cold.Response, warm.Response) {
		t.Fatalf("cached no-match response diverged: cold=%+v warm=%+v", cold.Response, warm.Response)
	}
	if warm.TimingsMs["empty_result_cache_hit"] != 1 {
		t.Fatalf("repeated no-match search missed the empty-result cache: %+v", warm.TimingsMs)
	}
	if warm.TimingsMs["rows_ms"] != 0 {
		t.Fatalf("cache hit still ran a rows scan (rows_ms=%.2f)", warm.TimingsMs["rows_ms"])
	}

	// A fresh store over the same database has cold caches: its response must
	// be byte-identical to the cached one.
	fresh := NewStore(d)
	freshRes, err := fresh.GetGalleryPage(ctx, opts)
	if err != nil {
		t.Fatalf("fresh no-match search: %v", err)
	}
	if !reflect.DeepEqual(cold.Response, freshRes.Response) {
		t.Fatalf("fresh run diverged from cached no-match: cold=%+v fresh=%+v", cold.Response, freshRes.Response)
	}

	// A cursor-shaped request consumes the same cache and stays identical to
	// a fresh run of the same request shape.
	cursorOpts := PageOptions{
		Page: 2, PageSize: 9, Filters: &Filters{Prompt: "qz"},
		Cursor: EncodeGalleryCursor(5, "stats-000004"), Direction: "next",
	}
	cursorWarm, err := s.GetGalleryPage(ctx, cursorOpts)
	if err != nil {
		t.Fatalf("cursor no-match search: %v", err)
	}
	freshCursor, err := fresh.GetGalleryPage(ctx, cursorOpts)
	if err != nil {
		t.Fatalf("fresh cursor no-match search: %v", err)
	}
	if cursorWarm.TimingsMs["empty_result_cache_hit"] != 1 {
		t.Fatalf("cursor request missed the empty-result cache: %+v", cursorWarm.TimingsMs)
	}
	if !reflect.DeepEqual(cursorWarm.Response, freshCursor.Response) {
		t.Fatalf("cursor no-match response diverged: warm=%+v fresh=%+v", cursorWarm.Response, freshCursor.Response)
	}

	// Counts-on no-match must seed the same cache for the list-only path.
	countsRes, err := s.GetGalleryPage(ctx, PageOptions{Page: 1, PageSize: 9, Filters: &Filters{Prompt: "qz"}, IncludeCounts: true})
	if err != nil {
		t.Fatalf("counts-on no-match search: %v", err)
	}
	if countsRes.Response.Total != 0 || countsRes.Response.TotalPages != 1 || countsRes.Response.Page != 1 {
		t.Fatalf("counts-on no-match response unexpected: %+v", countsRes.Response)
	}
	listOnly, err := s.GetGalleryPage(ctx, opts)
	if err != nil {
		t.Fatalf("list-only after counts-on: %v", err)
	}
	if listOnly.TimingsMs["empty_result_cache_hit"] != 1 {
		t.Fatalf("counts-on no-match did not seed the list-only path: %+v", listOnly.TimingsMs)
	}
	if !reflect.DeepEqual(cold.Response, listOnly.Response) {
		t.Fatalf("list-only response diverged: cold=%+v listOnly=%+v", cold.Response, listOnly.Response)
	}
}

func TestGalleryVersionBumpInvalidatesCachedStats(t *testing.T) {
	s, d, metrics := openGalleryStoreWithMetrics(t)
	ctx := context.Background()
	seedGalleryStatsRows(t, d, 3)

	opts := PageOptions{Page: 1, PageSize: 9, IncludeCounts: true, IncludeTotalBytes: true}
	first, err := s.GetGalleryPage(ctx, opts)
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	if first.Response.Total != 3 || first.Response.TotalBytes != 3*128 {
		t.Fatalf("first stats unexpected: %+v", first.Response)
	}
	if loads := statsLoadMetricCount(metrics); loads != 1 {
		t.Fatalf("first request loads=%d, want 1", loads)
	}

	// Cached repeat.
	if _, err := s.GetGalleryPage(ctx, opts); err != nil {
		t.Fatalf("cached request: %v", err)
	}
	if loads := statsLoadMetricCount(metrics); loads != 1 {
		t.Fatalf("cached request loads=%d, want 1", loads)
	}

	// Version bump (prompt update bumps the gallery version) must invalidate.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE gallery_entries SET prompt = 'renamed subject' WHERE id = 'stats-000000'`)
		return err
	}); err != nil {
		t.Fatalf("mutate row: %v", err)
	}
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		return bumpGalleryVersionOnConn(ctx, conn)
	}); err != nil {
		t.Fatalf("bump version: %v", err)
	}
	second, err := s.GetGalleryPage(ctx, opts)
	if err != nil {
		t.Fatalf("post-bump request: %v", err)
	}
	if second.Response.Total != 3 {
		t.Fatalf("post-bump total=%d, want 3", second.Response.Total)
	}
	if loads := statsLoadMetricCount(metrics); loads != 2 {
		t.Fatalf("post-bump request loads=%d, want 2 (cache must be invalidated)", loads)
	}
}

func TestGalleryStatsCacheEviction(t *testing.T) {
	s, d, metrics := openGalleryStoreWithMetrics(t)
	ctx := context.Background()
	seedGalleryStatsRows(t, d, 10)

	// Fill the count cache past capacity; each distinct filter is one entry.
	for i := 0; i < 600; i++ {
		if _, err := s.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 9,
			Filters:       &Filters{Prompt: fmt.Sprintf("stats subject %d", i)},
			IncludeCounts: true,
		}); err != nil {
			t.Fatalf("fill request %d: %v", i, err)
		}
	}

	// The first filter was evicted: re-querying it must reload.
	if _, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 9,
		Filters:       &Filters{Prompt: "stats subject 0"},
		IncludeCounts: true,
	}); err != nil {
		t.Fatalf("evicted re-query: %v", err)
	}
	if loads := statsLoadMetricCount(metrics); loads != 601 {
		t.Fatalf("loads=%d, want 601 (600 fill + 1 after eviction)", loads)
	}

	// The last-filled filter survived: cached.
	if _, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 9,
		Filters:       &Filters{Prompt: "stats subject 599"},
		IncludeCounts: true,
	}); err != nil {
		t.Fatalf("surviving re-query: %v", err)
	}
	if loads := statsLoadMetricCount(metrics); loads != 601 {
		t.Fatalf("loads=%d after surviving re-query, want 601", loads)
	}
}

func TestGalleryPageAnchorRecyclingBoundsTable(t *testing.T) {
	s, d, _ := openGalleryStoreWithMetrics(t)
	ctx := context.Background()
	seedGalleryStatsRows(t, d, 40)

	version := func() int64 {
		var ver int64
		if err := d.Read(ctx, func(conn *sql.Conn) error {
			var err error
			ver, err = db.GetGalleryVersion(ctx, conn)
			return err
		}); err != nil {
			t.Fatalf("read version: %v", err)
		}
		return ver
	}

	insertAnchor := func(galleryVersion int64, queryKey string, page int) {
		t.Helper()
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			_, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_page_anchors (
				   query_key, page_size, page, sort_seq, image_id, created_at, updated_at, gallery_version
				 ) VALUES (?, 9, ?, ?, ?, ?, ?, ?)`,
				queryKey, page, page*9, fmt.Sprintf("anchor-%d", page), nowStr, nowStr, galleryVersion,
			)
			return err
		}); err != nil {
			t.Fatalf("insert anchor: %v", err)
		}
	}

	anchorCount := func() (total int, stale int) {
		t.Helper()
		cur := version()
		if err := d.Read(ctx, func(conn *sql.Conn) error {
			rows, err := conn.QueryContext(ctx, `SELECT gallery_version FROM gallery_page_anchors`)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var v int64
				if err := rows.Scan(&v); err != nil {
					return err
				}
				total++
				if v != cur {
					stale++
				}
			}
			return rows.Err()
		}); err != nil {
			t.Fatalf("count anchors: %v", err)
		}
		return total, stale
	}

	// Simulate 8 version changes with deep-page traffic leaving anchors behind:
	// each bump recycles the previous version's anchors in one small batch.
	for round := 0; round < 8; round++ {
		insertAnchor(version(), "query-a", 100)
		insertAnchor(version(), "query-b", 250)
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			return bumpGalleryVersionOnConn(ctx, conn)
		}); err != nil {
			t.Fatalf("bump version: %v", err)
		}
		if total, stale := anchorCount(); stale != 0 {
			t.Fatalf("round %d: %d stale anchors survived recycling (total=%d)", round, stale, total)
		}
	}
	if total, stale := anchorCount(); total > galleryAnchorTotalCap || stale != 0 {
		t.Fatalf("anchor table unbounded: total=%d stale=%d cap=%d", total, stale, galleryAnchorTotalCap)
	}

	// Deep-page queries keep working (parity): anchors are reseeded on demand.
	if _, err := s.GetGalleryPage(ctx, PageOptions{Page: 4, PageSize: 9, IncludeCounts: true}); err != nil {
		t.Fatalf("deep page after recycling: %v", err)
	}
}

func TestGalleryPageAnchorRecycleCap(t *testing.T) {
	_, d, _ := openTestGalleryStore(t)
	ctx := context.Background()

	var version int64
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		var err error
		version, err = db.GetGalleryVersion(ctx, conn)
		return err
	}); err != nil {
		t.Fatalf("read version: %v", err)
	}

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		for i := 0; i < 60; i++ {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_page_anchors (
				   query_key, page_size, page, sort_seq, image_id, created_at, updated_at, gallery_version
				 ) VALUES (?, 9, ?, ?, ?, ?, ?, ?)`,
				fmt.Sprintf("q-%02d", i), i, i*9, fmt.Sprintf("id-%02d", i), nowStr, nowStr, version,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed anchors: %v", err)
	}

	// Stale-version rows go first, then the cap trims the oldest current rows
	// in batch-sized passes until the table fits.
	for pass := 0; pass < 2; pass++ {
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			return recycleGalleryPageAnchorsWithLimits(ctx, conn, version, 10, 40)
		}); err != nil {
			t.Fatalf("recycle pass %d: %v", pass, err)
		}
	}
	var remaining int
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_page_anchors`).Scan(&remaining)
	}); err != nil {
		t.Fatalf("count anchors: %v", err)
	}
	if remaining != 40 {
		t.Fatalf("anchor rows=%d, want 40 after cap trims", remaining)
	}
}

func TestGalleryBothStatsGroupedQueryEquivalence(t *testing.T) {
	s, d, _ := openGalleryStoreWithMetrics(t)
	ctx := context.Background()
	seedGalleryStatsRows(t, d, 6)

	// Duplicate filenames must count per row but contribute MAX(bytes) once;
	// NULL bytes contribute nothing; the empty filename is its own group.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(ctx,
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes)
			 VALUES (?, ?, '1024x1024', ?, '2026-01-01T00:00:00+00:00', ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		rows := []struct {
			id       string
			filename string
			bytes    any
		}{
			{"dup-a", "shared.png", 100},
			{"dup-b", "shared.png", 300},
			{"null-bytes", "nulled.png", nil},
			{"empty-name", "", 50},
		}
		for _, r := range rows {
			if _, err := stmt.ExecContext(ctx, r.id, "grouped equivalence prompt", r.filename, r.bytes); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed equivalence rows: %v", err)
	}

	// Reference values from the two separate queries the both-kind replaces,
	// restricted to the same filtered row set.
	refWhere, refArgs := BuildGalleryFilterWhere(&Filters{Prompt: "grouped equivalence"}, d.FTSAvailable())
	var refCount int
	var refBytes any
	if err := d.Read(ctx, func(conn *sql.Conn) error {
		innerRef := combineWhere(refWhere, "bytes IS NOT NULL")
		if err := conn.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(bytes), 0) FROM (
			   SELECT filename, MAX(bytes) AS bytes FROM gallery_entries`+innerRef+` GROUP BY filename
			 )`, refArgs...).Scan(&refBytes); err != nil {
			return err
		}
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries`+refWhere, refArgs...).Scan(&refCount)
	}); err != nil {
		t.Fatalf("reference queries: %v", err)
	}

	opts := PageOptions{Page: 1, PageSize: 9, Filters: &Filters{Prompt: "grouped equivalence"}, IncludeCounts: true, IncludeTotalBytes: true}
	res, err := s.GetGalleryPage(ctx, opts)
	if err != nil {
		t.Fatalf("both-kind request: %v", err)
	}
	if res.Response.Total != refCount {
		t.Fatalf("total=%d, want %d", res.Response.Total, refCount)
	}
	if res.Response.TotalBytes != refBytes.(int64) {
		t.Fatalf("total_bytes=%d, want %v", res.Response.TotalBytes, refBytes)
	}
}
