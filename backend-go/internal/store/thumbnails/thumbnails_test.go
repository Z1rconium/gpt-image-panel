package thumbnails

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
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
}
