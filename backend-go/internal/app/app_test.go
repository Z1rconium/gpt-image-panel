package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

func TestContainerSingleHTTPPoolLifecycleAndReloader(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return filepath.Join(tmp, "app.sqlite3"), true
		case "IMAGES_DIR":
			return filepath.Join(tmp, "images"), true
		case "THUMBNAILS_DIR":
			return filepath.Join(tmp, "images", "thumbs"), true
		case "MASKS_DIR":
			return filepath.Join(tmp, "images", "masks"), true
		case "ALLOW_UNAUTHENTICATED":
			return "true", true
		case "GO_DISPATCHERS_ENABLED":
			return "false", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfgStore := config.NewStore(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := New(ctx, cfgStore, nil)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	if c.HTTPPool == nil || c.Reloader == nil || c.DB == nil {
		t.Fatalf("expected non-nil HTTPPool, Reloader, and DB")
	}
	if err := c.Reloader.Reload(ctx, true); err != nil {
		t.Fatalf("Reloader.Reload: %v", err)
	}
	c.StartupMaintenance(ctx)
	c.StartWorkers()

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDrain()
	c.Shutdown(drainCtx)
}
