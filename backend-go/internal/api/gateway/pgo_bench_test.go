package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/app"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func makeBenchPNG(w, h int, fill color.NRGBA) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// BenchmarkPGOWorkload exercises hot paths across middleware, static precompressed/nonce serving,
// gallery SQLite + FTS queries, JSON serialization, progress group commit, and pure-Go imaging.
func BenchmarkPGOWorkload(b *testing.B) {
	if err := imaging.InitVips(); err != nil {
		b.Fatalf("InitVips: %v", err)
	}
	tmp := b.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	imagesDir := filepath.Join(tmp, "images")
	thumbsDir := filepath.Join(imagesDir, "thumbs")
	masksDir := filepath.Join(imagesDir, "masks")
	buildDir := filepath.Join(tmp, "frontend")
	immDir := filepath.Join(buildDir, "_app", "immutable")
	for _, d := range []string{imagesDir, thumbsDir, masksDir, immDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	_ = os.WriteFile(filepath.Join(buildDir, "index.html"), []byte(`<!doctype html><script>window.__boot=1;</script>`), 0o600)
	_ = os.WriteFile(filepath.Join(immDir, "app.js"), bytes.Repeat([]byte("export const x = 1;\n"), 120), 0o600)
	_ = os.WriteFile(filepath.Join(immDir, "app.js.br"), []byte("br-asset-payload"), 0o600)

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
		case "FRONTEND_BUILD_DIR":
			return buildDir, true
		case "ALLOW_UNAUTHENTICATED":
			return "true", true
		case "CSRF_ORIGIN_CHECK_ENABLED":
			return "false", true
		default:
			return "", false
		}
	})
	if err != nil {
		b.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(1024)
	database, err := db.Open(cfgStore, metrics, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	ctx := context.Background()
	if err := database.EnsureSchema(ctx); err != nil {
		b.Fatal(err)
	}

	// Seed 400 gallery rows for realistic pagination, FTS, and JSON serialization work.
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		stmt, err := conn.PrepareContext(ctx, `INSERT INTO gallery_entries (
			id, prompt, size, filename, created_at, model, quality, output_format,
			n, api_path, api_preset_name, favorite, bytes, sort_seq
		) VALUES (?, ?, '1024x1024', ?, '2026-12-01T12:00:00+00:00', 'gpt-image-2', 'auto', 'png', 1, '/v1/images/generations', 'Default', ?, 2048, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i := 0; i < 400; i++ {
			fav := 0
			if i%5 == 0 {
				fav = 1
			}
			if _, err := stmt.ExecContext(ctx, fmt.Sprintf("img-%04d", i), fmt.Sprintf("studio portrait lighting %d", i%40), fmt.Sprintf("img-%04d.png", i), fav, i+1); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}

	ijStore := ijstore.NewStore(database, metrics)
	_, units, err := ijStore.EnqueueImageJob(ctx, &ijstore.JobRecord{JobID: "pgo-job", Status: "queued"}, "generation", map[string]any{"prompt": "hi"}, 4, "p1", "Default", "/v1/images/generations", nil, 0, 10, 10, 4096)
	if err != nil {
		b.Fatal(err)
	}
	tokens := make([]string, len(units))
	for i := range units {
		tok := fmt.Sprintf("pgo-tok-%d", i)
		claimed, cerr := ijStore.ClaimNextImageJobUnit(ctx, "w-pgo", tok, "2099-01-01T00:00:00Z", "2026-01-01T00:00:00Z", 10, 2, 5)
		if cerr != nil || claimed == nil {
			b.Fatalf("claim failed: %v", cerr)
		}
		tokens[i] = tok
	}

	container, cerr := app.New(ctx, cfgStore, nil, app.WithDB(database), app.WithMetrics(metrics))
	if cerr != nil {
		b.Fatalf("app.New: %v", cerr)
	}
	defer container.Shutdown(ctx)
	gw := New(container)
	handler := gw.Handler()

	primaryPNG := makeBenchPNG(96, 96, color.NRGBA{R: 120, G: 140, B: 180, A: 255})
	resultPNG := makeBenchPNG(96, 96, color.NRGBA{R: 200, G: 90, B: 60, A: 255})
	maskPNG := makeBenchPNG(96, 96, color.NRGBA{R: 0, G: 0, B: 0, A: 128})
	chromaPNG := makeBenchPNG(96, 96, color.NRGBA{R: 0, G: 255, B: 0, A: 255})
	pbOpts := imaging.PasteBackOptions{OutputFormat: "png"}
	searchBody := []byte(`{"page":1,"page_size":20,"prompt":"portrait"}`)
	sseSample := []byte("event: response.image_generation_call.partial_image\ndata: {\"type\":\"response.image_generation_call.partial_image\",\"partial_image_index\":0,\"b64_json\":\"QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo=\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}}\n\n")

	if err := os.WriteFile(filepath.Join(imagesDir, "img-0000.png"), primaryPNG, 0o600); err != nil {
		b.Fatal(err)
	}
	thumbName, ok := media.ThumbnailFilenameForImage("img-0000.png")
	if !ok {
		b.Fatal("ThumbnailFilenameForImage failed")
	}
	thumbBytes, _, _, _, herr := imaging.RenderThumbnailWebPFromFile(filepath.Join(imagesDir, "img-0000.png"), 64, 10<<20, 10_000_000)
	if herr != nil {
		b.Fatalf("RenderThumbnailWebPFromFile: %v", herr)
	}
	if err := os.WriteFile(filepath.Join(thumbsDir, thumbName), thumbBytes, 0o600); err != nil {
		b.Fatal(err)
	}
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE gallery_entries SET thumbnail_filename = ? WHERE id = 'img-0000'`, thumbName)
		return err
	}); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// 1a. Middleware + gallery list query + JSON + gzip
		req := httptest.NewRequest(http.MethodGet, "/api/gallery?page=1&page_size=20", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("gallery list status=%d", rec.Code)
		}

		// 1b. Middleware + gallery FTS POST search + JSON + gzip
		reqSearch := httptest.NewRequest(http.MethodPost, "/api/gallery/search", bytes.NewReader(searchBody))
		reqSearch.Header.Set("Content-Type", "application/json")
		reqSearch.Header.Set("Accept-Encoding", "gzip")
		recSearch := httptest.NewRecorder()
		handler.ServeHTTP(recSearch, reqSearch)
		if recSearch.Code != http.StatusOK {
			b.Fatalf("gallery search status=%d", recSearch.Code)
		}

		// 2. Static precompressed immutable asset
		reqStatic := httptest.NewRequest(http.MethodGet, "/_app/immutable/app.js", nil)
		reqStatic.Header.Set("Accept-Encoding", "br")
		recStatic := httptest.NewRecorder()
		handler.ServeHTTP(recStatic, reqStatic)
		if recStatic.Code != http.StatusOK {
			b.Fatalf("static status=%d", recStatic.Code)
		}

		// 3. Index CSP nonce HTML + gzip
		reqIdx := httptest.NewRequest(http.MethodGet, "/", nil)
		reqIdx.Header.Set("Accept-Encoding", "gzip")
		recIdx := httptest.NewRecorder()
		handler.ServeHTTP(recIdx, reqIdx)
		if recIdx.Code != http.StatusOK {
			b.Fatalf("index status=%d", recIdx.Code)
		}

		// 4. Pure-Go imaging paste-back & thumbnail delivery + SSE parsing + periodic chroma removal
		if _, _, _, perr := imaging.PasteBackBytes(resultPNG, primaryPNG, maskPNG, pbOpts, 10<<20, 10_000_000); perr != nil {
			b.Fatalf("PasteBackBytes: %v", perr)
		}
		reqThumb := httptest.NewRequest(http.MethodGet, "/api/thumb/img-0000.png", nil)
		recThumb := httptest.NewRecorder()
		handler.ServeHTTP(recThumb, reqThumb)
		if recThumb.Code != http.StatusOK {
			b.Fatalf("thumb status=%d", recThumb.Code)
		}
		if err := upstream.IterBoundedSSEJSONEvents(bytes.NewReader(sseSample), 64*1024, 16*1024, "pgo", func(map[string]any) error {
			return nil
		}); err != nil {
			b.Fatalf("IterBoundedSSEJSONEvents: %v", err)
		}
		if i%4 == 0 {
			if _, _, cerr := imaging.RemoveChromaBackground(chromaPNG, "chroma_green", 10_000_000); cerr != nil {
				b.Fatalf("RemoveChromaBackground: %v", cerr)
			}
		}

		// 5. Periodic group-commit progress batching
		if i%10 == 0 {
			var wg sync.WaitGroup
			for j := range units {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					_, _ = ijStore.UpdateImageJobUnitProgressBatched(ctx, units[idx].UnitID, tokens[idx], "rendering", "pgo", nil)
				}(j)
			}
			wg.Wait()
		}
	}
}
