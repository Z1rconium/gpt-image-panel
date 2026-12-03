package gallery

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func seedBenchDB(t *testing.T, rowCount int) (*Store, *db.DB) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	imagesDir := filepath.Join(tmp, "images")
	thumbsDir := filepath.Join(imagesDir, "thumbs")
	masksDir := filepath.Join(imagesDir, "masks")
	for _, dir := range []string{imagesDir, thumbsDir, masksDir} {
		_ = os.MkdirAll(dir, 0o755)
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
	d, err := db.Open(config.NewStore(cfg), observability.NewMetricsStore(100), slog.Default())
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

	ctx := context.Background()
	sizes := []string{"1024x1024", "1536x1024", "1024x1536"}
	models := []string{"gpt-image-2", "gpt-image-1"}
	presets := []string{"Default", "Studio", "Draft"}

	const batchSize = 5000
	for start := 0; start < rowCount; start += batchSize {
		end := min(rowCount, start+batchSize)
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			stmt, err := conn.PrepareContext(
				ctx,
				`INSERT INTO gallery_entries (
				   id, prompt, size, filename, created_at, model, quality, output_format,
				   n, api_path, api_preset_name, favorite, bytes, sort_seq
				 ) VALUES (?, ?, ?, ?, ?, ?, 'auto', 'png', 1, '/v1/images/generations', ?, ?, ?, ?)`,
			)
			if err != nil {
				return err
			}
			defer func() { _ = stmt.Close() }()
			for idx := start; idx < end; idx++ {
				fav := 0
				if idx%7 == 0 {
					fav = 1
				}
				if _, err := stmt.ExecContext(
					ctx,
					fmt.Sprintf("img-%06d", idx),
					fmt.Sprintf("benchmark prompt %d p%d", idx%100, idx%10),
					sizes[idx%len(sizes)],
					fmt.Sprintf("img-%06d.png", idx),
					fmt.Sprintf("2026-05-18T12:%02d:%02d", idx%60, idx%60),
					models[idx%len(models)],
					presets[idx%len(presets)],
					fav,
					128+(idx%8192),
					idx+1,
				); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed batch %d: %v", start, err)
		}
	}
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		for _, pair := range []struct {
			k, v string
			c    int
		}{
			{"model", "gpt-image-2", rowCount / 2},
			{"model", "gpt-image-1", rowCount / 2},
			{"preset", "Default", rowCount / 3},
			{"preset", "Studio", rowCount / 3},
			{"preset", "Draft", rowCount / 3},
			{"size", "1024x1024", rowCount / 3},
			{"size", "1536x1024", rowCount / 3},
			{"size", "1024x1536", rowCount / 3},
		} {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO gallery_filter_options (kind, value, ref_count, updated_at) VALUES (?, ?, ?, '2026-05-18T12:00:00+00:00')`,
				pair.k, pair.v, pair.c,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed filter options: %v", err)
	}

	return NewStore(d), d
}

func measureLatencies(t *testing.T, iters int, fn func(iter int) error) (p50, p95 float64) {
	t.Helper()
	samples := make([]float64, 0, iters)
	for i := 0; i < iters; i++ {
		started := time.Now()
		if err := fn(i); err != nil {
			t.Fatalf("iteration %d failed: %v", i, err)
		}
		samples = append(samples, float64(time.Since(started).Nanoseconds())/1e6)
	}
	sort.Float64s(samples)
	p50 = samples[int(float64(len(samples)-1)*0.50)]
	p95 = samples[int(float64(len(samples)-1)*0.95)]
	return p50, p95
}

func TestGalleryQueryBenchmarks(t *testing.T) {
	if os.Getenv("RUN_GO_BENCHMARKS") != "true" {
		t.Skip("set RUN_GO_BENCHMARKS=true to run P2 Go vs Python gallery benchmarks")
	}

	ctx := context.Background()

	s10k, _ := seedBenchDB(t, 10000)
	p50, p95 := measureLatencies(t, 30, func(_ int) error {
		_, err := s10k.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 20, Filters: &Filters{Prompt: "benchmark prompt 4"},
			IncludeTotalBytes: true, IncludeCounts: true, IncludeFilterOptions: true,
		})
		return err
	})
	t.Logf("10k gallery_page_query_baseline: p50=%.2fms p95=%.2fms (py baseline p50=11.58ms p95=12.26ms)", p50, p95)

	p50, p95 = measureLatencies(t, 30, func(_ int) error {
		_, err := s10k.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 9, Filters: &Filters{Prompt: "benchmark prompt 4"},
			IncludeTotalBytes: true, IncludeCounts: true, IncludeFilterOptions: true,
		})
		return err
	})
	t.Logf("10k gallery_page_query_baseline (page_size=9): p50=%.2fms p95=%.2fms (py baseline p50=11.58ms p95=12.26ms)", p50, p95)

	page1, err := s10k.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 20, Filters: &Filters{Prompt: "benchmark prompt 4"}, IncludeCounts: true,
	})
	if err != nil || page1.Response.NextCursor == nil {
		t.Fatalf("seed cursor: %v", err)
	}
	cur := *page1.Response.NextCursor
	p50, p95 = measureLatencies(t, 30, func(_ int) error {
		_, err := s10k.GetGalleryPage(ctx, PageOptions{
			Page: 2, PageSize: 20, Filters: &Filters{Prompt: "benchmark prompt 4"},
			IncludeCounts: true, Cursor: cur, Direction: "next",
		})
		return err
	})
	t.Logf("10k gallery_cursor_query_baseline: p50=%.2fms p95=%.2fms (py baseline p50=16.07ms p95=16.37ms)", p50, p95)

	page1Size9, err := s10k.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 9, Filters: &Filters{Prompt: "benchmark prompt 4"}, IncludeCounts: true,
	})
	if err != nil || page1Size9.Response.NextCursor == nil {
		t.Fatalf("seed cursor page_size=9: %v", err)
	}
	curSize9 := *page1Size9.Response.NextCursor
	p50, p95 = measureLatencies(t, 30, func(_ int) error {
		_, err := s10k.GetGalleryPage(ctx, PageOptions{
			Page: 2, PageSize: 9, Filters: &Filters{Prompt: "benchmark prompt 4"},
			IncludeCounts: true, Cursor: curSize9, Direction: "next",
		})
		return err
	})
	t.Logf("10k gallery_cursor_query_baseline (page_size=9): p50=%.2fms p95=%.2fms (py baseline p50=16.07ms p95=16.37ms)", p50, p95)

	s100k, _ := seedBenchDB(t, 100000)
	one := 1

	p50, p95 = measureLatencies(t, 20, func(_ int) error {
		_, err := s100k.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 9, IncludeCounts: true, IncludeFilterOptions: true,
		})
		return err
	})
	t.Logf("100k first_page_no_prompt: p50=%.2fms p95=%.2fms (py baseline p50=9.91ms p95=11.84ms)", p50, p95)

	// Deep page 5000 (cold seed + warm anchor)
	coldStart := time.Now()
	_, err = s100k.GetGalleryPage(ctx, PageOptions{Page: 5000, PageSize: 9, IncludeCounts: true})
	if err != nil {
		t.Fatalf("100k deep_page cold: %v", err)
	}
	coldMs := float64(time.Since(coldStart).Nanoseconds()) / 1e6
	p50, p95 = measureLatencies(t, 20, func(_ int) error {
		_, err := s100k.GetGalleryPage(ctx, PageOptions{Page: 5000, PageSize: 9, IncludeCounts: true})
		return err
	})
	t.Logf("100k deep_page_no_prompt (page 5000): cold=%.2fms warm p50=%.2fms p95=%.2fms (py baseline p50=13.46ms p95=20.09ms)", coldMs, p50, p95)

	p50, p95 = measureLatencies(t, 20, func(_ int) error {
		_, err := s100k.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 9,
			Filters:       &Filters{Model: "gpt-image-2", Preset: "Default", Size: "1024x1024", Favorite: &one},
			IncludeCounts: true, IncludeFilterOptions: true,
		})
		return err
	})
	t.Logf("100k combined_filters: p50=%.2fms p95=%.2fms (py baseline p50=5.70ms p95=19.53ms)", p50, p95)

	p50, p95 = measureLatencies(t, 20, func(_ int) error {
		_, err := s100k.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 9, Filters: &Filters{Prompt: "p4"}, IncludeCounts: true,
		})
		return err
	})
	t.Logf("100k short_prompt_like: p50=%.2fms p95=%.2fms (py baseline p50=5.88ms p95=32.57ms)", p50, p95)

	p100k, _ := s100k.GetGalleryPage(ctx, PageOptions{Page: 1, PageSize: 9, IncludeCounts: false, IncludeFilterOptions: false})
	cur100k := *p100k.Response.NextCursor
	p50, p95 = measureLatencies(t, 20, func(_ int) error {
		_, err := s100k.GetGalleryPage(ctx, PageOptions{
			Page: 2, PageSize: 9, IncludeCounts: false, IncludeFilterOptions: false, Cursor: cur100k, Direction: "next",
		})
		return err
	})
	t.Logf("100k lightweight_cursor_page: p50=%.2fms p95=%.2fms (py baseline p50=5.74ms p95=5.90ms)", p50, p95)

	p50, p95 = measureLatencies(t, 20, func(_ int) error {
		_, err := s100k.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 9, Filters: &Filters{Prompt: "benchmark prompt 4"}, IncludeCounts: true,
		})
		return err
	})
	t.Logf("100k prompt_fts_common: p50=%.2fms p95=%.2fms", p50, p95)

	p50, p95 = measureLatencies(t, 20, func(_ int) error {
		_, err := s100k.GetGalleryPage(ctx, PageOptions{
			Page: 1, PageSize: 9, Filters: &Filters{Prompt: "nonexistent unicorn 999"}, IncludeCounts: true,
		})
		return err
	})
	t.Logf("100k prompt_fts_rare: p50=%.2fms p95=%.2fms", p50, p95)
}
