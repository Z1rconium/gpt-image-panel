package assistant

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func seedAssistantTestEnv(t *testing.T, allowMaxConcurrency int) (*config.Store, *db.DB, *settingsstore.Store, *gallerystore.Store, *coordination.Store, *ijstore.Store, *galleryjobs.Service, *Service) {
	return seedAssistantTestEnvWithPool(t, allowMaxConcurrency)
}

func seedAssistantTestEnvWithPool(t *testing.T, allowMaxConcurrency int, poolOpts ...httpx.PoolOption) (*config.Store, *db.DB, *settingsstore.Store, *gallerystore.Store, *coordination.Store, *ijstore.Store, *galleryjobs.Service, *Service) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		case "ALLOW_UNAUTHENTICATED":
			return "true", true
		case "ALLOW_PLAINTEXT_SECRETS":
			return "true", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if allowMaxConcurrency > 0 {
		cfg.AIAssistantMaxConcurrency = allowMaxConcurrency
	}
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(64)
	database, err := db.Open(cfgStore, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}

	pool := httpx.NewClientPool(cfg, poolOpts...)
	t.Cleanup(pool.Close)
	coord := coordination.NewStore(database)
	st := settingsstore.NewStore(database, cfgStore)
	gal := gallerystore.NewStore(database)
	ij := ijstore.NewStore(database, metrics)
	gj := galleryjobs.NewService(cfgStore, coord, gal, st, metrics, nil)
	vp := visionpreviews.NewService(cfgStore, metrics)
	svc := NewService(cfgStore, coord, st, gal, ij, gj, vp, metrics, WithHTTPPool(pool))
	gj.SetAIAnalyzeRunner(svc.RunAIAnalyzeJob)
	t.Cleanup(func() { svc.Drain() })
	return cfgStore, database, st, gal, coord, ij, gj, svc
}

func TestAssistantHealthDisabledAndMissingConfig(t *testing.T) {
	_, _, _, _, _, _, _, svc := seedAssistantTestEnv(t, 2)
	res := svc.AssistantHealth(context.Background(), nil)
	if res.Status != "error" || res.StatusCode == nil || *res.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected error status_code=400 when unconfigured, got %+v", res)
	}
}

func TestAssistantSlotLimiterCapAndLeaseLoss(t *testing.T) {
	_, _, _, _, coord, _, _, svc := seedAssistantTestEnv(t, 1)

	ctx := context.Background()
	entered := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = svc.slots.WithSlot(ctx, 10, func(slotCtx context.Context) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	err := svc.slots.WithSlot(ctx, 10, func(context.Context) error { return nil })
	var domErr *coreerrors.DomainError
	if !errors.As(err, &domErr) || domErr.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 concurrency error while slot held, got %v", err)
	}
	close(release)
	wg.Wait()
	svc.Drain()

	// Pre-occupy background slot via another owner so local semaphore admits but SQLite slot acquisition rejects with 429.
	now := time.Now().UTC()
	slot, err := coord.AcquireBackgroundSlot(ctx, assistantSlotPrefix, "other-worker", 1, now.Add(time.Minute), now)
	if err != nil || slot == "" {
		t.Fatalf("AcquireBackgroundSlot=(%q,%v)", slot, err)
	}
	err = svc.slots.WithSlot(ctx, 10, func(context.Context) error { return nil })
	if !errors.As(err, &domErr) || domErr.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when DB slot exhausted, got %v", err)
	}
	_, _ = coord.ReleaseBackgroundSlot(ctx, slot, "other-worker", now)
}

func TestBatchAnalyzePrevalidatesRuntimeBeforeReservingCapacity(t *testing.T) {
	_, _, _, _, coord, _, _, svc := seedAssistantTestEnv(t, 2)
	_, err := svc.BatchAnalyzeGallery(context.Background(), assistantschema.AssistantGalleryBatchAnalyzeRequest{
		IDs:            []string{"img-1"},
		TargetLanguage: "en",
	})
	var domErr *coreerrors.DomainError
	if !errors.As(err, &domErr) || domErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 when AI Assistant unconfigured, got %v", err)
	}
	cnt, _ := coord.CountActiveGalleryJobs(context.Background(), galleryjobs.KindAIAnalyze, time.Now().UTC())
	if cnt != 0 {
		t.Fatalf("expected 0 active ai_analyze jobs after prevalidation failure, got %d", cnt)
	}
}
