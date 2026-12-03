package thumbnails

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func TestThumbnailJobLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")
	imagesDir := filepath.Join(dir, "images")
	thumbsDir := filepath.Join(dir, "thumbs")
	_ = os.MkdirAll(imagesDir, 0o755)
	_ = os.WriteFile(filepath.Join(imagesDir, "a.png"), []byte("png"), 0o600)

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		case "IMAGES_DIR":
			return imagesDir, true
		case "THUMBNAILS_DIR":
			return thumbsDir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := config.NewStore(cfg)
	database, err := db.Open(cfgStore, observability.NewMetricsStore(64), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	now := time.Now().UTC()
	st := NewStore(database, cfgStore)

	if ok, err := st.Enqueue(ctx, "a.png", false, now); err != nil || !ok {
		t.Fatalf("Enqueue=(%v,%v)", ok, err)
	}
	if has, err := st.HasClaimableJob(ctx, now); err != nil || !has {
		t.Fatalf("HasClaimableJob=(%v,%v)", has, err)
	}
	job, err := st.ClaimNextJob(ctx, "w1", now.Add(time.Minute), now)
	if err != nil || job == nil || job.Attempts != 1 || job.Status != "running" {
		t.Fatalf("ClaimNextJob=(%+v,%v)", job, err)
	}
	// Fail up to maxAttempts=2 -> requeued on 1st fail, deleted on 2nd fail
	if ok, err := st.FailJob(ctx, "a.png", "w1", "oops1", 2, now); err != nil || !ok {
		t.Fatalf("FailJob1=(%v,%v)", ok, err)
	}
	job2, err := st.ClaimNextJob(ctx, "w2", now.Add(time.Minute), now)
	if err != nil || job2 == nil || job2.Attempts != 2 {
		t.Fatalf("ClaimNextJob2=(%+v,%v)", job2, err)
	}
	if ok, err := st.CompleteJob(ctx, "a.png", "w2"); err != nil || !ok {
		t.Fatalf("CompleteJob=(%v,%v)", ok, err)
	}
	if has, err := st.HasClaimableJob(ctx, now); err != nil || has {
		t.Fatalf("expected no remaining claimable jobs, got (%v,%v)", has, err)
	}

	// CompleteJobWithThumbnail persists thumbnail_filename and deletes the owned job atomically.
	_ = os.WriteFile(filepath.Join(imagesDir, "b.png"), []byte("png"), 0o600)
	err = database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, e := conn.ExecContext(
			ctx,
			`INSERT INTO gallery_entries (id, prompt, size, filename, created_at, bytes, favorite, sort_seq)
			 VALUES ('id-b', 'test', '64x64', 'b.png', ?, 3, 0, 1)`,
			utils.UTCNow(now),
		)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.Enqueue(ctx, "b.png", false, now); err != nil || !ok {
		t.Fatalf("Enqueue b=(%v,%v)", ok, err)
	}
	jobB, err := st.ClaimNextJob(ctx, "w3", now.Add(time.Minute), now)
	if err != nil || jobB == nil {
		t.Fatalf("ClaimNextJob b=(%+v,%v)", jobB, err)
	}
	if ok, err := st.CompleteJobWithThumbnail(ctx, "b.png", "w3", "b-thumb.webp"); err != nil || !ok {
		t.Fatalf("CompleteJobWithThumbnail=(%v,%v)", ok, err)
	}
	var gotThumb string
	err = database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT thumbnail_filename FROM gallery_entries WHERE id = 'id-b'`).Scan(&gotThumb)
	})
	if err != nil || gotThumb != "b-thumb.webp" {
		t.Fatalf("thumbnail_filename=%q err=%v", gotThumb, err)
	}
	if has, err := st.HasClaimableJob(ctx, now); err != nil || has {
		t.Fatalf("expected no remaining claimable jobs after CompleteJobWithThumbnail, got (%v,%v)", has, err)
	}
}
