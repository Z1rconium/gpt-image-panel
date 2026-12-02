package snippets

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func openTestSnippetsStore(t *testing.T) *Store {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.sqlite3")
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATA_DIR":
			return tmp, true
		case "DATABASE_FILE":
			return dbPath, true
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
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	return NewStore(d)
}

func TestSnippetsCRUD(t *testing.T) {
	t.Parallel()

	s := openTestSnippetsStore(t)
	ctx := context.Background()

	created, err := s.Create(ctx, "Sunset", "golden hour 100%_test", true)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.ID == "" || !created.Favorite {
		t.Fatalf("unexpected created snippet: %+v", created)
	}

	// Escaped LIKE wildcard search
	matched, err := s.List(ctx, "100%_")
	if err != nil || len(matched) != 1 || matched[0].ID != created.ID {
		t.Fatalf("List escaped wildcard: got %+v, err=%v", matched, err)
	}
	noMatch, err := s.List(ctx, "100XYZ")
	if err != nil || len(noMatch) != 0 {
		t.Fatalf("expected no match for unescaped wildcard pattern, got %+v, err=%v", noMatch, err)
	}

	newTitle := "Sunrise"
	updated, err := s.Update(ctx, created.ID, &newTitle, nil, nil)
	if err != nil || updated == nil || updated.Title != "Sunrise" {
		t.Fatalf("Update: got %+v, err=%v", updated, err)
	}

	missing, err := s.Update(ctx, "missing-id", &newTitle, nil, nil)
	if err != nil || missing != nil {
		t.Fatalf("Update missing: got %+v, err=%v", missing, err)
	}

	deleted, err := s.Delete(ctx, created.ID)
	if err != nil || !deleted {
		t.Fatalf("Delete: got (%v, %v)", deleted, err)
	}
	deletedAgain, err := s.Delete(ctx, created.ID)
	if err != nil || deletedAgain {
		t.Fatalf("Delete missing: got (%v, %v)", deletedAgain, err)
	}
}
