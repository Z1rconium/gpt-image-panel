package gallery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
)

func TestDeepPageAnchorOffsetParityAndPlans(t *testing.T) {
	// Not t.Parallel(): seeds 21k rows and runs multiple queries/EXPLAIN checks.
	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()
	const rowCount = 21050

	const batchSize = 5000
	for start := 0; start < rowCount; start += batchSize {
		end := min(rowCount, start+batchSize)
		if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
			stmt, err := conn.PrepareContext(
				ctx,
				`INSERT INTO gallery_entries (
				   id, prompt, size, filename, created_at, model, quality, output_format,
				   n, api_path, api_preset_name, favorite, bytes, sort_seq
				 ) VALUES (?, ?, '1024x1024', ?, '2026-05-18T12:00:00+00:00', 'gpt-image-2', 'auto', 'png', 1, '/v1/images/generations', 'Default', ?, 256, ?)`,
			)
			if err != nil {
				return err
			}
			defer func() { _ = stmt.Close() }()
			for idx := start; idx < end; idx++ {
				id := fmt.Sprintf("img-%06d", idx)
				prompt := fmt.Sprintf("plain scene %d", idx)
				fav := 0
				if idx%5 < 3 {
					prompt = fmt.Sprintf("searchable aurora frame %d", idx)
					fav = 1
				}
				seq := int64(idx + 1)
				if idx >= 9898 && idx <= 9903 {
					// Tied sort_seq across page boundaries.
					seq = 9900
				}
				if _, err := stmt.ExecContext(ctx, id, prompt, id+".png", fav, seq); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed batch %d: %v", start, err)
		}
	}

	loadAllIDs := func(whereSQL string, args ...any) []string {
		var ids []string
		err := d.Read(ctx, func(conn *sql.Conn) error {
			rows, err := conn.QueryContext(ctx, `SELECT id FROM gallery_entries `+whereSQL+` ORDER BY sort_seq DESC, id DESC`, args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				ids = append(ids, id)
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatalf("loadAllIDs(%q): %v", whereSQL, err)
		}
		return ids
	}

	allIDs := loadAllIDs("")
	if len(allIDs) != rowCount {
		t.Fatalf("unexpected rowCount %d", len(allIDs))
	}

	assertPageMatches := func(t *testing.T, expectedIDs []string, filters *Filters, page, pageSize int, includeCounts bool) *PageResult {
		t.Helper()
		res, err := s.GetGalleryPage(ctx, PageOptions{
			Page:          page,
			PageSize:      pageSize,
			Filters:       filters,
			IncludeCounts: includeCounts,
		})
		if err != nil {
			t.Fatalf("GetGalleryPage(page=%d, size=%d, counts=%v): %v", page, pageSize, includeCounts, err)
		}
		total := len(expectedIDs)
		totalPages := max((total+pageSize-1)/pageSize, 1)
		effectivePage := page
		if includeCounts {
			effectivePage = min(page, totalPages)
		}
		start := (effectivePage - 1) * pageSize
		end := min(total, start+pageSize)
		var wantIDs []string
		if start < total {
			wantIDs = expectedIDs[start:end]
		}
		gotIDs := make([]string, len(res.Response.Images))
		for i, img := range res.Response.Images {
			gotIDs[i] = img.ID
		}
		if len(wantIDs) == 0 && len(gotIDs) == 0 {
			return res
		}
		if !reflect.DeepEqual(gotIDs, wantIDs) {
			t.Fatalf("page=%d size=%d mismatch: got first/last=%v..%v (len=%d), want %v..%v (len=%d)",
				page, pageSize, gotIDs[:min(3, len(gotIDs))], gotIDs[max(0, len(gotIDs)-2):], len(gotIDs),
				wantIDs[:min(3, len(wantIDs))], wantIDs[max(0, len(wantIDs)-2):], len(wantIDs))
		}
		wantPrev := effectivePage > 1
		wantNext := end < total
		if res.Response.HasPrev != wantPrev || res.Response.HasNext != wantNext {
			t.Fatalf("page=%d size=%d flags=(%v,%v), want=(%v,%v)",
				page, pageSize, res.Response.HasPrev, res.Response.HasNext, wantPrev, wantNext)
		}
		if wantPrev && res.Response.PrevCursor == nil {
			t.Fatalf("page=%d size=%d missing PrevCursor", page, pageSize)
		}
		if wantNext && res.Response.NextCursor == nil {
			t.Fatalf("page=%d size=%d missing NextCursor", page, pageSize)
		}
		if !wantPrev && res.Response.PrevCursor != nil {
			t.Fatalf("page=%d size=%d unexpected PrevCursor", page, pageSize)
		}
		if !wantNext && res.Response.NextCursor != nil {
			t.Fatalf("page=%d size=%d unexpected NextCursor", page, pageSize)
		}
		if scanRows, ok := res.TimingsMs["anchor_scan_rows"]; ok && scanRows > float64(pageSize+1) {
			t.Fatalf("page=%d size=%d anchor_scan_rows=%.0f exceeds %d", page, pageSize, scanRows, pageSize+1)
		}
		return res
	}

	// 1. Page sizes 9, 20, 100 and pageDelta 0, 1, 99, 100, 101 across anchored offset (>10000).
	for _, tc := range []struct {
		pageSize   int
		anchorPage int
	}{
		{9, 1113},  // offset = 10008 > 10000
		{20, 502},  // offset = 10020 > 10000
		{100, 102}, // offset = 10100 > 10000
	} {
		// Seed exact anchor at tc.anchorPage.
		_ = assertPageMatches(t, allIDs, nil, tc.anchorPage, tc.pageSize, true)

		for _, delta := range []int{0, 1, 99, 100, 101} {
			// Keep only anchors <= anchorPage so delta=99, 100, 101 measure from anchorPage cleanly.
			if err := d.WriteTx(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, `DELETE FROM gallery_page_anchors WHERE page_size = ? AND page > ?`, tc.pageSize, tc.anchorPage)
				return err
			}); err != nil {
				t.Fatalf("cleanup anchors: %v", err)
			}
			targetPage := tc.anchorPage + delta
			res := assertPageMatches(t, allIDs, nil, targetPage, tc.pageSize, true)
			if res.TimingsMs["anchor_scan_rows"] > float64(tc.pageSize+1) {
				t.Fatalf("size=%d delta=%d scanned %.0f rows", tc.pageSize, delta, res.TimingsMs["anchor_scan_rows"])
			}
		}

		// Partial last page & out-of-range empty page.
		lastPage := (rowCount + tc.pageSize - 1) / tc.pageSize
		assertPageMatches(t, allIDs, nil, lastPage, tc.pageSize, true)
		assertPageMatches(t, allIDs, nil, lastPage+5, tc.pageSize, true)
		emptyRes := assertPageMatches(t, allIDs, nil, lastPage+5, tc.pageSize, false)
		if len(emptyRes.Response.Images) != 0 {
			t.Fatalf("expected 0 images beyond lastPage with IncludeCounts=false, got %d", len(emptyRes.Response.Images))
		}
	}

	// 2. Filtered deep pages (Favorite + FTS) exceeding offset > 10000.
	favOne := 1
	favIDs := loadAllIDs("WHERE favorite = ?", 1)
	if len(favIDs) <= 10200 {
		t.Fatalf("expected >10200 favorite rows, got %d", len(favIDs))
	}
	assertPageMatches(t, favIDs, &Filters{Favorite: &favOne}, 105, 100, true)
	assertPageMatches(t, favIDs, &Filters{Favorite: &favOne}, 125, 100, true)

	ftsWhere := "WHERE rowid IN (SELECT rowid FROM gallery_entries_fts WHERE gallery_entries_fts MATCH ?)"
	ftsIDs := loadAllIDs(ftsWhere, FTSPhraseQuery("searchable aurora"))
	if len(ftsIDs) <= 10200 {
		t.Fatalf("expected >10200 FTS rows, got %d", len(ftsIDs))
	}
	assertPageMatches(t, ftsIDs, &Filters{Prompt: "searchable aurora"}, 105, 100, true)
	assertPageMatches(t, ftsIDs, &Filters{Prompt: "searchable aurora"}, 125, 100, true)

	// 3. Version bump invalidates stale anchors cleanly.
	if _, err := s.UpdateGalleryEntry(ctx, "img-000000", map[string]any{"prompt": "updated deep check"}); err != nil {
		t.Fatalf("UpdateGalleryEntry: %v", err)
	}
	allAfterUpdate := loadAllIDs("")
	assertPageMatches(t, allAfterUpdate, nil, 150, 100, true)

	// 4. Context cancellation propagates error cleanly.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.GetGalleryPage(canceledCtx, PageOptions{Page: 150, PageSize: 100}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 5. EXPLAIN QUERY PLAN for OFFSET keyset queries must use indexes/FTS without full gallery_entries SCAN.
	planQueries := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "unfiltered",
			sql:  `EXPLAIN QUERY PLAN SELECT ` + galleryColumnsSQL + ` FROM gallery_entries WHERE (sort_seq, id) < (?, ?) ORDER BY sort_seq DESC, id DESC LIMIT ? OFFSET ?`,
			args: []any{11000, "img-011000", 101, 9999},
		},
		{
			name: "favorite",
			sql:  `EXPLAIN QUERY PLAN SELECT ` + galleryColumnsSQL + ` FROM gallery_entries WHERE favorite = ? AND (sort_seq, id) < (?, ?) ORDER BY sort_seq DESC, id DESC LIMIT ? OFFSET ?`,
			args: []any{1, 11000, "img-011000", 101, 9999},
		},
		{
			name: "model",
			sql:  `EXPLAIN QUERY PLAN SELECT ` + galleryColumnsSQL + ` FROM gallery_entries WHERE model = ? AND (sort_seq, id) < (?, ?) ORDER BY sort_seq DESC, id DESC LIMIT ? OFFSET ?`,
			args: []any{"gpt-image-2", 11000, "img-011000", 101, 9999},
		},
		{
			name: "fts",
			sql:  `EXPLAIN QUERY PLAN SELECT ` + galleryColumnsSQL + ` FROM gallery_entries WHERE rowid IN ( SELECT rowid FROM gallery_entries_fts WHERE gallery_entries_fts MATCH ? ) AND prompt COLLATE NOCASE LIKE ? ESCAPE '\' AND (sort_seq, id) < (?, ?) ORDER BY sort_seq DESC, id DESC LIMIT ? OFFSET ?`,
			args: []any{`"sea" AND "rch" AND "abl" AND "e a" AND "uro" AND "ra"`, "%searchable aurora%", 11000, "img-011000", 101, 9999},
		},
	}
	for _, pq := range planQueries {
		var details []string
		err := d.Read(ctx, func(conn *sql.Conn) error {
			rows, err := conn.QueryContext(ctx, pq.sql, pq.args...)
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
			t.Fatalf("EXPLAIN %s: %v", pq.name, err)
		}
		joined := strings.Join(details, " | ")
		if strings.Contains(joined, "SCAN gallery_entries ") || strings.HasPrefix(joined, "SCAN gallery_entries") {
			t.Fatalf("EXPLAIN %s regressed to full table SCAN: %s", pq.name, joined)
		}
		t.Logf("EXPLAIN %s: %s", pq.name, joined)
	}
}

func TestGalleryRowScannerNoAliasingAcrossNullAndNonNullRows(t *testing.T) {
	t.Parallel()

	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()

	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		// Row 1: all nullable columns populated.
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO gallery_entries (
				id, prompt, size, filename, thumbnail_filename, created_at, completed_at,
				image_width, image_height, sent_prompt, revised_prompt, reported_size, reported_quality,
				upstream_duration_ms, chroma_status, diagnostics, model, quality, output_format,
				output_compression, complexity, frame_count, frame_duration_ms, markup_applied,
				background, response_format, n, api_path, api_preset_name, duration, favorite,
				bytes, sha256, sort_seq, mask_coverage, paste_back, paste_back_scale, safety_identifier
			) VALUES (
				'row-1', 'p1', '1024x1024', 'f1.png', 't1.webp', '2026-01-01T00:00:01Z', '2026-01-01T00:00:02Z',
				1024, 768, 'sent-1', 'rev-1', '1024x768', 'high',
				123, 'applied', '["diag-1"]', 'gpt-image-2', 'high', 'png',
				90, 'high', 2, 100, 1,
				'transparent', 'b64_json', '2', '/v1/images/generations', 'Default', '1.2s', 1,
				1111, 'sha-1', 30, 0.25, 'applied', 1.5, 'sid-1'
			)`); err != nil {
			return err
		}
		// Row 2: all nullable columns NULL.
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO gallery_entries (
				id, prompt, size, filename, created_at, favorite, sort_seq
			) VALUES (
				'row-2', 'p2', '512x512', 'f2.png', '2026-01-01T00:00:03Z', 0, 20
			)`); err != nil {
			return err
		}
		// Row 3: distinct non-NULL values for every nullable column.
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO gallery_entries (
				id, prompt, size, filename, thumbnail_filename, created_at, completed_at,
				image_width, image_height, sent_prompt, revised_prompt, reported_size, reported_quality,
				upstream_duration_ms, chroma_status, diagnostics, model, quality, output_format,
				output_compression, complexity, frame_count, frame_duration_ms, markup_applied,
				background, response_format, n, api_path, api_preset_name, duration, favorite,
				bytes, sha256, sort_seq, mask_coverage, paste_back, paste_back_scale, safety_identifier
			) VALUES (
				'row-3', 'p3', '1536x1024', 'f3.png', 't3.webp', '2026-01-01T00:00:04Z', '2026-01-01T00:00:05Z',
				1536, 1024, 'sent-3', 'rev-3', '1536x1024', 'low',
				456, 'not_detected', '["diag-3"]', 'gpt-image-1', 'low', 'webp',
				80, 'low', 4, 200, 0,
				'opaque', 'url', '3', '/v1/images/edits', 'Studio', '3.4s', 0,
				3333, 'sha-3', 10, 0.75, 'skipped:decode', 2.0, 'sid-3'
			)`); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed null/non-null rows: %v", err)
	}

	assertRow1 := func(e galleryschema.GalleryEntry) {
		t.Helper()
		if e.ID != "row-1" || e.ThumbnailFilename == nil || *e.ThumbnailFilename != "t1.webp" ||
			e.CompletedAt == nil || *e.CompletedAt != "2026-01-01T00:00:02Z" ||
			e.ImageWidth == nil || *e.ImageWidth != 1024 || e.ImageHeight == nil || *e.ImageHeight != 768 ||
			e.SentPrompt == nil || *e.SentPrompt != "sent-1" || e.RevisedPrompt == nil || *e.RevisedPrompt != "rev-1" ||
			e.UpstreamDurationMs == nil || *e.UpstreamDurationMs != 123 ||
			e.ChromaStatus == nil || *e.ChromaStatus != "applied" ||
			!reflect.DeepEqual(e.Diagnostics, []string{"diag-1"}) ||
			e.Model == nil || *e.Model != "gpt-image-2" ||
			e.OutputCompression == nil || *e.OutputCompression != 90 ||
			e.FrameCount == nil || *e.FrameCount != 2 || e.FrameDurationMs == nil || *e.FrameDurationMs != 100 ||
			e.MarkupApplied == nil || !*e.MarkupApplied ||
			e.N == nil || *e.N != 2 ||
			!e.Favorite || e.Bytes == nil || *e.Bytes != 1111 ||
			e.MaskCoverage == nil || *e.MaskCoverage != 0.25 ||
			e.PasteBack == nil || *e.PasteBack != "applied" ||
			e.PasteBackScale == nil || *e.PasteBackScale != 1.5 ||
			e.SafetyIdentifier == nil || *e.SafetyIdentifier != "sid-1" {
			t.Fatalf("row-1 mutated or mismatched: %+v", e)
		}
	}
	assertRow2 := func(e galleryschema.GalleryEntry) {
		t.Helper()
		if e.ID != "row-2" || e.ThumbnailFilename != nil || e.CompletedAt != nil ||
			e.ImageWidth != nil || e.ImageHeight != nil || e.SentPrompt != nil || e.RevisedPrompt != nil ||
			e.ReportedSize != nil || e.ReportedQuality != nil || e.UpstreamDurationMs != nil ||
			e.ChromaStatus != nil || e.Diagnostics == nil || len(e.Diagnostics) != 0 ||
			e.Model != nil || e.Quality != nil || e.OutputFormat != nil || e.OutputCompression != nil ||
			e.Complexity != nil || e.FrameCount != nil || e.FrameDurationMs != nil || e.MarkupApplied != nil ||
			e.Background != nil || e.ResponseFormat != nil || e.N != nil ||
			e.APIPath != nil || e.APIPresetName != nil || e.Duration != nil || e.Favorite ||
			e.Bytes != nil || e.MaskCoverage != nil || e.PasteBack != nil || e.PasteBackScale != nil ||
			e.SafetyIdentifier != nil {
			t.Fatalf("row-2 expected nil pointers and empty non-nil Diagnostics, got: %+v", e)
		}
	}
	assertRow3 := func(e galleryschema.GalleryEntry) {
		t.Helper()
		if e.ID != "row-3" || e.Model == nil || *e.Model != "gpt-image-1" ||
			e.MarkupApplied == nil || *e.MarkupApplied ||
			e.N == nil || *e.N != 3 ||
			e.Bytes == nil || *e.Bytes != 3333 ||
			e.MaskCoverage == nil || *e.MaskCoverage != 0.75 ||
			e.PasteBackScale == nil || *e.PasteBackScale != 2.0 ||
			!reflect.DeepEqual(e.Diagnostics, []string{"diag-3"}) {
			t.Fatalf("row-3 mismatched: %+v", e)
		}
	}

	page, err := s.GetGalleryPage(ctx, PageOptions{Page: 1, PageSize: 10})
	if err != nil || len(page.Response.Images) != 3 {
		t.Fatalf("GetGalleryPage: %v len=%d", err, len(page.Response.Images))
	}
	assertRow1(page.Response.Images[0])
	assertRow2(page.Response.Images[1])
	assertRow3(page.Response.Images[2])

	// Check prev cursor reversal path with PageSize=2 from a tail cursor.
	prevPage, err := s.GetGalleryPage(ctx, PageOptions{
		Page: 1, PageSize: 2, Cursor: EncodeGalleryCursor(10, "row-3"), Direction: "prev",
	})
	if err != nil || len(prevPage.Response.Images) != 2 || prevPage.Response.Images[0].ID != "row-1" || prevPage.Response.Images[1].ID != "row-2" {
		t.Fatalf("prevPage mismatch: %+v err=%v", prevPage, err)
	}
	assertRow1(prevPage.Response.Images[0])
	assertRow2(prevPage.Response.Images[1])

	// Check GetGalleryEntriesByIDs order preservation and isolation.
	byIDs, err := s.GetGalleryEntriesByIDs(ctx, []string{"row-3", "row-1", "missing", "row-2", "row-1"})
	if err != nil || len(byIDs) != 3 {
		t.Fatalf("GetGalleryEntriesByIDs: err=%v len=%d", err, len(byIDs))
	}
	assertRow3(byIDs[0])
	assertRow1(byIDs[1])
	assertRow2(byIDs[2])

	// Check IterGalleryExportRows SHA256 isolation.
	var exported []ExportRow
	if err := s.IterGalleryExportRows(ctx, nil, func(row ExportRow) error {
		exported = append(exported, row)
		return nil
	}); err != nil || len(exported) != 3 {
		t.Fatalf("IterGalleryExportRows: err=%v len=%d", err, len(exported))
	}
	assertRow1(exported[0].Entry)
	assertRow2(exported[1].Entry)
	assertRow3(exported[2].Entry)
	if exported[0].SHA256 == nil || *exported[0].SHA256 != "sha-1" ||
		exported[1].SHA256 != nil ||
		exported[2].SHA256 == nil || *exported[2].SHA256 != "sha-3" {
		t.Fatalf("exported SHA256 mismatch: %+v", exported)
	}
}

func TestGalleryRowScanAllocsByPageSize(t *testing.T) {
	s, d, _ := openTestGalleryStore(t)
	ctx := context.Background()
	err := d.WriteTx(ctx, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(ctx, `
			INSERT INTO gallery_entries (
				id, prompt, size, filename, created_at, model, quality, output_format,
				n, api_path, api_preset_name, favorite, bytes, sort_seq
			) VALUES (?, 'alloc bench prompt', '1024x1024', ?, '2026-01-01T00:00:00Z', 'gpt-image-2', 'high', 'png', '1', '/v1/images/generations', 'Default', 1, 2048, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i := 0; i < 120; i++ {
			id := fmt.Sprintf("alloc-%03d", i)
			if _, err := stmt.ExecContext(ctx, id, id+".png", i+1); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed alloc rows: %v", err)
	}

	_ = s
	for _, n := range []int{9, 20, 100} {
		if err := d.Read(ctx, func(conn *sql.Conn) error {
			q := `SELECT ` + galleryColumnsSQL + ` FROM gallery_entries ORDER BY sort_seq DESC, id DESC LIMIT ?`
			args := []any{n}
			allocs := testing.AllocsPerRun(20, func() {
				rows, err := queryGalleryRowsOnConn(ctx, conn, q, args, n)
				if err != nil || len(rows) != n {
					t.Fatalf("queryGalleryRowsOnConn(%d): len=%d err=%v", n, len(rows), err)
				}
			})
			t.Logf("queryGalleryRowsOnConn(limit=%d): %.1f allocs/run", n, allocs)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
