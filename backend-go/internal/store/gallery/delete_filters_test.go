package gallery

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestDeleteGalleryImagesByFiltersDeletesExactSetUnderConcurrentMods checks the
// P1-8 conditional-delete rework: matching IDs are collected into a temp set in
// keyset batches, then deleted with one set-based statement, while concurrent
// gallery modifications race the transaction. The deleted set must be exactly
// the rows matching the filter, with filter-option counters and on-disk files
// kept consistent.
func TestDeleteGalleryImagesByFiltersDeletesExactSetUnderConcurrentMods(t *testing.T) {
	s, d, imagesDir := openTestGalleryStore(t)
	ctx := context.Background()

	const (
		matchCount    = 520 // two keyset batches of 500
		keepCount     = 10
		insertedCount = 2
	)

	writeFile := func(fn string) {
		t.Helper()
		p := filepath.Join(imagesDir, fn)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", fn, err)
		}
	}

	seedAll := func() error {
		return d.WriteTx(ctx, func(conn *sql.Conn) error {
			stmt, err := conn.PrepareContext(ctx, `INSERT INTO gallery_entries
				(id, prompt, size, filename, created_at, model, api_preset_name, favorite, bytes, sort_seq)
				VALUES (?, 'seed prompt', '1024x1024', ?, '2026-01-01T00:00:00+00:00', ?, 'Default', 0, 10, ?)`)
			if err != nil {
				return err
			}
			defer func() { _ = stmt.Close() }()
			for i := 0; i < matchCount; i++ {
				if _, err := stmt.ExecContext(ctx, fmt.Sprintf("m1-%04d", i), fmt.Sprintf("m1-%04d.png", i), "m1", int64(i+1)); err != nil {
					return err
				}
			}
			for i := 0; i < keepCount; i++ {
				if _, err := stmt.ExecContext(ctx, fmt.Sprintf("m2-%04d", i), fmt.Sprintf("m2-%04d.png", i), "m2", 1000+int64(i)); err != nil {
					return err
				}
			}
			_, err = conn.ExecContext(ctx, `INSERT INTO gallery_filter_options (kind, value, ref_count, updated_at)
				VALUES ('model', 'm1', ?, '2026-01-01T00:00:00+00:00'), ('model', 'm2', ?, '2026-01-01T00:00:00+00:00')`,
				matchCount, keepCount)
			return err
		})
	}

	// Matching rows: model m1, sort_seq 1..520 (two batches exercise the keyset
	// cursor); non-matching rows: model m2 further down the sort.
	if err := seedAll(); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for i := 0; i < matchCount; i++ {
		writeFile(fmt.Sprintf("m1-%04d.png", i))
	}
	for i := 0; i < keepCount; i++ {
		writeFile(fmt.Sprintf("m2-%04d.png", i))
	}

	// Concurrent gallery modifications racing the delete: favorite flips on
	// non-matching rows plus new non-matching inserts. They must never widen or
	// shrink the deleted set.
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		modErr := d.WriteTx(ctx, func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, `UPDATE gallery_entries SET favorite = 1 WHERE model = 'm2'`); err != nil {
				return err
			}
			for i := 0; i < insertedCount; i++ {
				if _, err := conn.ExecContext(
					ctx,
					`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, model, api_preset_name, favorite, bytes, sort_seq)
					 VALUES (?, ?, '1024x1024', ?, '2026-01-01T00:00:01+00:00', 'm2', 'Default', 0, 10, ?)`,
					fmt.Sprintf("m2-new-%d", i), "seed prompt", fmt.Sprintf("m2-new-%d.png", i), 2000+int64(i),
				); err != nil {
					return err
				}
				writeFile(fmt.Sprintf("m2-new-%d.png", i))
			}
			return nil
		})
		if modErr != nil {
			t.Error(modErr)
		}
	}()

	close(start)
	removed, removedFiles, err := s.DeleteGalleryImagesByFilters(ctx, &Filters{Model: "m1"})
	wg.Wait()
	if err != nil {
		t.Fatalf("DeleteGalleryImagesByFilters: %v", err)
	}
	if removed != matchCount {
		t.Fatalf("expected %d removed rows, got %d", matchCount, removed)
	}
	if removedFiles != matchCount {
		t.Fatalf("expected %d removed files, got %d", matchCount, removedFiles)
	}

	if err := d.Read(ctx, func(conn *sql.Conn) error {
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries WHERE model = 'm1'`).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Fatalf("expected no m1 rows left, got %d", n)
		}
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM gallery_entries WHERE model = 'm2'`).Scan(&n); err != nil {
			return err
		}
		if want := keepCount + insertedCount; n != want {
			t.Fatalf("expected %d m2 rows kept, got %d", want, n)
		}
		if err := conn.QueryRowContext(ctx, `SELECT ref_count FROM gallery_filter_options WHERE kind = 'model' AND value = 'm2'`).Scan(&n); err != nil {
			return err
		}
		if n != keepCount {
			t.Fatalf("expected m2 filter option ref_count %d, got %d", keepCount, n)
		}
		rows, err := conn.QueryContext(ctx, `SELECT value FROM gallery_filter_options WHERE kind = 'model'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		var values []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return err
			}
			values = append(values, v)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(values) != 1 || values[0] != "m2" {
			t.Fatalf("expected only the m2 model option to remain, got %v", values)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify state: %v", err)
	}

	// On-disk files: every removed m1 file gone, every kept m2 file present.
	if _, err := os.Stat(filepath.Join(imagesDir, "m1-0000.png")); !os.IsNotExist(err) {
		t.Fatalf("m1 file still on disk (stat err: %v)", err)
	}
	if _, err := os.Stat(filepath.Join(imagesDir, "m2-0000.png")); err != nil {
		t.Fatalf("m2 file missing: %v", err)
	}
}
