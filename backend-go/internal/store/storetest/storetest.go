// Package storetest provides deterministic, fixed-seed data generation and
// throwaway database opening for the store-layer benchmarks described in
// plan/db-optimization-2026-12-18.md (B0).
//
// Every helper opens or fills an independent temporary database through the
// real migration path (db.Open + EnsureSchema + HandshakeSchema). It never
// touches a running business database. All generated content derives from a
// fixed seed, so two runs of the same spec produce byte-identical rows and
// baseline/candidate binaries seeded from the same code see identical data.
package storetest

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

// DefaultSeed is the fixed seed used when a spec does not override it.
const DefaultSeed = 20261218

// GallerySpec describes one deterministic gallery snapshot.
type GallerySpec struct {
	// Rows is the number of gallery_entries to insert.
	Rows int
	// Seed drives every pseudo-random choice; defaults to DefaultSeed.
	Seed uint64
	// Collections is the number of regular collections.
	Collections int
	// CollectionSize is the number of items in each regular collection.
	CollectionSize int
	// HugeCollectionSize is the item count of one extra large collection
	// (0 disables it).
	HugeCollectionSize int
	// EmptyCollections is the number of collections left with no items.
	EmptyCollections int
}

// OpenDB opens a fresh database inside dir through the real migration path.
// The caller owns the returned *db.DB and must Close it.
func OpenDB(t testing.TB, dir string) *db.DB {
	t.Helper()
	dbPath := filepath.Join(dir, "app.sqlite3")
	imagesDir := filepath.Join(dir, "images")
	for _, d := range []string{
		imagesDir,
		filepath.Join(imagesDir, "thumbs"),
		filepath.Join(imagesDir, "masks"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return dir, true
		case "DATABASE_FILE":
			return dbPath, true
		case "IMAGES_DIR":
			return imagesDir, true
		case "THUMBNAILS_DIR":
			return filepath.Join(imagesDir, "thumbs"), true
		case "MASKS_DIR":
			return filepath.Join(imagesDir, "masks"), true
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
	return d
}

// OpenTempDB opens a fresh database in its own independent temporary
// directory (one per call), so every benchmark round starts from the same
// initial snapshot and never shares state with another round.
func OpenTempDB(t testing.TB) *db.DB {
	t.Helper()
	return OpenDB(t, t.TempDir())
}

// imageID returns the deterministic id of gallery row i.
func imageID(i int) string {
	return fmt.Sprintf("img-%08d", i)
}

// ImageID exposes the deterministic row id so benchmarks can reference rows.
func ImageID(i int) string {
	return imageID(i)
}

// CollectionID returns the deterministic id of collection c.
// c == -1 addresses the huge collection; c <= -2 addresses empty collections.
func CollectionID(c int, spec GallerySpec) string {
	switch {
	case c == -1:
		return "col-huge"
	case c <= -2:
		return fmt.Sprintf("col-empty-%d", -2-c)
	default:
		return fmt.Sprintf("col-%04d", c)
	}
}

var (
	sizes   = []string{"1024x1024", "1536x1024", "1024x1536"}
	quality = []string{"auto", "high", "low"}
	formats = []string{"png", "webp", "jpeg"}
)

// hotModels is the hot/cold model distribution: one hot model takes the
// bulk of rows while a long tail of cold models shares the rest.
var hotModels = []string{
	"gpt-image-2", // hot
	"gpt-image-1", "gpt-image-1.5", "flux-pro", "flux-dev", "sdxl",
	"midjourney-v6", "ideogram-v2", "recraft-v3", "kolors", "hunyuan",
}

// SeedGallery fills a fresh database with the deterministic snapshot
// described by spec. It covers the B0 matrix: duplicate filenames, NULL
// bytes, tied sort_seq, NULL item positions, hot/cold model distribution
// and mixed Chinese/English prompts for FTS5.
func SeedGallery(ctx context.Context, d *db.DB, spec GallerySpec) error {
	seed := spec.Seed
	if seed == 0 {
		seed = DefaultSeed
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	const batchSize = 5000
	for start := 0; start < spec.Rows; start += batchSize {
		end := min(spec.Rows, start+batchSize)
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			stmt, err := conn.PrepareContext(ctx, `
				INSERT INTO gallery_entries (
				   id, prompt, size, filename, created_at, model, quality, output_format,
				   n, api_path, api_preset_name, favorite, bytes, sort_seq
				 ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, '/v1/images/generations', ?, ?, ?, ?)`)
			if err != nil {
				return err
			}
			defer func() { _ = stmt.Close() }()
			for i := start; i < end; i++ {
				id := imageID(i)
				// Mixed Chinese/English prompts; a stable searchable phrase
				// appears on a known fraction for FTS5 benchmarks.
				var prompt string
				switch {
				case i%11 == 0:
					prompt = fmt.Sprintf("searchable aurora frame %d 极光", i)
				case i%7 == 0:
					prompt = fmt.Sprintf("中文提示词 山水风景 第 %d 张", i)
				default:
					prompt = fmt.Sprintf("benchmark prompt %d p%d", i%100, i%10)
				}
				// Duplicate filenames: ~1/50 rows share the previous row's
				// filename so GROUP BY filename has real duplicates.
				filename := id + ".png"
				if i > 0 && i%50 == 0 {
					filename = imageID(i-1) + ".png"
				}
				// Empty bytes: ~1/13 rows keep bytes NULL.
				var bytes any
				if i%13 != 0 {
					bytes = 128 + rng.IntN(8192)
				}
				// Tied sort_seq: a deliberate tie cluster around the middle.
				seq := int64(i + 1)
				mid := spec.Rows / 2
				if spec.Rows > 100 && i >= mid && i < mid+6 {
					seq = int64(mid)
				}
				// Hot/cold models: 85% hot model, rest spread across the tail.
				model := hotModels[0]
				if rng.IntN(100) >= 85 {
					model = hotModels[1+rng.IntN(len(hotModels)-1)]
				}
				fav := 0
				if i%7 == 0 {
					fav = 1
				}
				if _, err := stmt.ExecContext(
					ctx,
					id,
					prompt,
					sizes[i%len(sizes)],
					filename,
					fmt.Sprintf("2026-05-18T12:%02d:%02d+00:00", i%60, i%60),
					model,
					quality[i%len(quality)],
					formats[i%len(formats)],
					"Default",
					fav,
					bytes,
					seq,
				); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("seed gallery rows %d..%d: %w", start, end, err)
		}
	}

	// Filter options mirror the seeded distribution so filter benchmarks do
	// not pay a rebuild.
	if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		now := "2026-05-18T12:00:00+00:00"
		for _, pair := range []struct {
			k, v string
			c    int
		}{
			{"model", "gpt-image-2", spec.Rows * 85 / 100},
			{"preset", "Default", spec.Rows},
			{"size", "1024x1024", spec.Rows / 3},
			{"size", "1536x1024", spec.Rows / 3},
			{"size", "1024x1536", spec.Rows / 3},
		} {
			if _, err := conn.ExecContext(ctx,
				`INSERT OR REPLACE INTO gallery_filter_options (kind, value, ref_count, updated_at) VALUES (?, ?, ?, ?)`,
				pair.k, pair.v, pair.c, now,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("seed filter options: %w", err)
	}

	return seedCollections(ctx, d, spec)
}

// seedCollections creates the regular, huge and empty collections plus their
// items. Item positions exercise NULL position (never manually ordered) and
// explicit positions, and added_at ties.
func seedCollections(ctx context.Context, d *db.DB, spec GallerySpec) error {
	if spec.Rows == 0 {
		return nil
	}
	now := "2026-05-18T12:00:00+00:00"
	type col struct {
		id   string
		name string
		pos  int
		n    int
	}
	cols := make([]col, 0, spec.Collections+1+spec.EmptyCollections)
	for c := 0; c < spec.Collections; c++ {
		cols = append(cols, col{id: CollectionID(c, spec), name: fmt.Sprintf("Collection %d", c), pos: c, n: spec.CollectionSize})
	}
	if spec.HugeCollectionSize > 0 {
		cols = append(cols, col{id: CollectionID(-1, spec), name: "Huge", pos: spec.Collections, n: spec.HugeCollectionSize})
	}
	for e := 0; e < spec.EmptyCollections; e++ {
		cols = append(cols, col{id: CollectionID(-2-e, spec), name: fmt.Sprintf("Empty %d", e), pos: spec.Collections + 1 + e, n: 0})
	}

	return d.WriteTx(ctx, func(conn *sql.Conn) error {
		for _, c := range cols {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO gallery_collections (id, name, asset_alias, position, is_default, created_at, updated_at)
				VALUES (?, ?, NULL, ?, 0, ?, ?)`, c.id, c.name, c.pos, now, now); err != nil {
				return err
			}
		}
		stmt, err := conn.PrepareContext(ctx, `
			INSERT OR IGNORE INTO gallery_collection_items (collection_id, image_id, added_at, position)
			VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, c := range cols {
			for k := 0; k < c.n && k < spec.Rows; k++ {
				// Spread items across the gallery deterministically.
				imgIdx := (k*997 + c.pos*31) % spec.Rows
				// NULL position for ~1/3 of items (never manually ordered),
				// explicit position otherwise; added_at ties every 10 items.
				var position any
				if k%3 != 0 {
					position = k
				}
				added := fmt.Sprintf("2026-05-18T12:%02d:%02d+00:00", (k/10)%60, k%60)
				if _, err := stmt.ExecContext(ctx, c.id, imageID(imgIdx), added, position); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SeedGenerateJobs fills generate_jobs with a deterministic job history.
// active is the number of queued/running jobs, history the number of
// completed/failed rows, modelling "few active + large history" and, with a
// large active count, a burst queue.
func SeedGenerateJobs(ctx context.Context, d *db.DB, active, history int, seed uint64) error {
	if seed == 0 {
		seed = DefaultSeed
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x5bd1e995))
	total := active + history
	const batchSize = 2000
	for start := 0; start < total; start += batchSize {
		end := min(total, start+batchSize)
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			stmt, err := conn.PrepareContext(ctx, `
				INSERT INTO generate_jobs (
				   job_id, status, stage, message, operation, prompt, size,
				   created_at, updated_at, model, quality, output_format
				) VALUES (?, ?, ?, ?, 'generate', ?, '1024x1024', ?, ?, 'gpt-image-2', 'auto', 'png')`)
			if err != nil {
				return err
			}
			defer func() { _ = stmt.Close() }()
			for i := start; i < end; i++ {
				status := "completed"
				switch {
				case i < active/2:
					status = "queued"
				case i < active:
					status = "running"
				case i%9 == 0:
					status = "failed"
				}
				stage := "done"
				if status == "queued" {
					stage = "queued"
				} else if status == "running" {
					stage = "generating"
				}
				id := fmt.Sprintf("job-%08d", i)
				created := fmt.Sprintf("2026-05-18T%02d:%02d:%02d+00:00", i%24, i%60, (i*7)%60)
				updated := fmt.Sprintf("2026-05-18T%02d:%02d:%02d+00:00", i%24, (i+1)%60, (i*7)%60)
				if _, err := stmt.ExecContext(ctx, id, status, stage, "msg", fmt.Sprintf("prompt %d", rng.IntN(1000)), created, updated); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("seed generate_jobs %d..%d: %w", start, end, err)
		}
	}
	return nil
}
