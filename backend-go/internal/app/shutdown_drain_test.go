package app

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func shutdownTestConfig(t *testing.T) *config.Config {
	t.Helper()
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
	return cfg
}

func assertDBQueryable(t *testing.T, database *db.DB, want bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := database.Read(ctx, func(conn *sql.Conn) error {
		var one int
		return conn.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
	})
	if want && err != nil {
		t.Fatalf("database is not queryable: %v", err)
	}
	if !want && err == nil {
		t.Fatal("database is still queryable after close")
	}
}

func TestShutdownDoesNotCloseDBAfterDrainTimeout(t *testing.T) {
	cfgStore := config.NewStore(shutdownTestConfig(t))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	container, err := New(ctx, cfgStore, nil)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}

	drainCtx, cancelDrain := context.WithCancel(context.Background())
	cancelDrain()
	container.Shutdown(drainCtx)

	// The canceled drain must leave the owned pools open for any writer that
	// is still finishing. Cleanup explicitly closes them after the assertion.
	assertDBQueryable(t, container.DB, true)
	container.closeOwnedDB(true)
	assertDBQueryable(t, container.DB, false)
}

func TestDrainStepReportsFailure(t *testing.T) {
	container := &Container{Logger: slog.Default()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if container.drainStep("timeout", nil, make(chan struct{}), ctx) {
		t.Fatal("timed-out drain reported success")
	}
	if container.drainStep("error", func() error { return errors.New("blocked") }, nil, context.Background()) {
		t.Fatal("failed drain reported success")
	}
	done := make(chan struct{})
	close(done)
	if !container.drainStep("done", nil, done, context.Background()) {
		t.Fatal("completed drain reported failure")
	}
}

func TestCloseOwnedDBFalsePreservesPool(t *testing.T) {
	cfgStore := config.NewStore(shutdownTestConfig(t))
	database, err := db.Open(cfgStore, observability.NewMetricsStore(16), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	container := &Container{DB: database, Logger: slog.Default(), ownsDB: true}
	container.closeOwnedDB(false)
	assertDBQueryable(t, database, true)
}
