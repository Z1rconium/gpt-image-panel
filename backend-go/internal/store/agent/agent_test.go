package agent

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

func seedAgentStoreTest(t *testing.T) (*Store, *gallery.Store, *db.DB) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "app.sqlite3")

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "DATA_DIR":
			return dir, true
		case "IMAGES_DIR":
			return filepath.Join(dir, "images"), true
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
	t.Cleanup(func() { _ = database.Close() })
	if err := database.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := database.HandshakeSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	return NewStore(database, cfgStore), gallery.NewStore(database), database
}

func TestAgentStoreConversationTurnBranchEventsAndLeases(t *testing.T) {
	st, gal, _ := seedAgentStoreTest(t)
	ctx := context.Background()

	// Create gallery image & asset pack collection
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	_, err := gal.AddToGallery(ctx, pngBuf.Bytes(), "img-a", "hero sprite", "1x1", "hero.png", nil)
	if err != nil {
		t.Fatalf("AddToGallery: %v", err)
	}
	alias := "hero"
	col, err := gal.CreateGalleryCollection(ctx, "Heroes", &alias)
	if err != nil {
		t.Fatalf("CreateGalleryCollection: %v", err)
	}
	if _, _, err := gal.AddGalleryCollectionItems(ctx, col.ID, []string{"img-a"}); err != nil {
		t.Fatalf("AddGalleryCollectionItems: %v", err)
	}

	conv, err := st.CreateConversation(ctx, "")
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}

	leaseExp := utils.UTCNow(time.Now().UTC().Add(time.Minute))
	tr1, created, err := st.CreateTurn(ctx, conv.ID, CreateTurnParams{
		ClientTurnID:       "client-turn-1",
		Text:               "Draw @hero walking",
		AssetCollectionIDs: []string{col.ID},
		Model:              "gpt-4o",
		ImageParams:        map[string]any{"size": "auto", "quality": "auto", "output_format": "png"},
		LeaseExpiresAt:     leaseExp,
	})
	if err != nil || !created || tr1 == nil {
		t.Fatalf("CreateTurn=(%v,%v,%v)", tr1, created, err)
	}

	// Idempotent replay even while queued/active
	trReplay, createdReplay, err := st.CreateTurn(ctx, conv.ID, CreateTurnParams{
		ClientTurnID:   "client-turn-1",
		Text:           "ignored",
		Model:          "gpt-4o",
		LeaseExpiresAt: leaseExp,
	})
	if err != nil || createdReplay || trReplay.ID != tr1.ID {
		t.Fatalf("expected replay, got %v created=%v err=%v", trReplay, createdReplay, err)
	}

	// Claim, fence write, lose lease check
	claimed, err := st.ClaimTurn(ctx, tr1.ID, "worker-1", time.Now().UTC().Add(time.Minute))
	if err != nil || !claimed {
		t.Fatalf("ClaimTurn=(%v,%v)", claimed, err)
	}
	owner1 := "worker-1"
	wrongOwner := "worker-2"
	if err := st.SetTurnRoundsUsed(ctx, tr1.ID, 1, &owner1); err != nil {
		t.Fatalf("SetTurnRoundsUsed: %v", err)
	}
	if err := st.SetTurnRoundsUsed(ctx, tr1.ID, 2, &wrongOwner); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for stale owner, got %v", err)
	}

	// Append events + update message content + finish turn
	lastSeq, err := st.AppendTurnEvents(ctx, tr1.ID, []PendingTurnEvent{
		{Type: "turn.started", Data: map[string]any{"turn_id": tr1.ID}},
		{Type: "turn.completed", Data: map[string]any{"rounds_used": 1}},
	}, 1, &owner1)
	if err != nil || lastSeq != 2 {
		t.Fatalf("AppendTurnEvents=(%d,%v)", lastSeq, err)
	}
	if _, err := st.FinishTurn(ctx, tr1.ID, "completed", nil, nil, nil, &owner1); err != nil {
		t.Fatalf("FinishTurn: %v", err)
	}

	// Snapshot should include asset_refs block attached cleanly on user message
	snap, err := st.BranchSnapshot(ctx, conv.ID, nil, 50)
	if err != nil || snap == nil || len(snap.Messages) != 2 {
		t.Fatalf("BranchSnapshot=(%+v,%v)", snap, err)
	}
	if len(snap.Messages[0].Blocks) != 1 || snap.Messages[0].Blocks[0]["type"] != "asset_refs" {
		t.Fatalf("expected asset_refs block on user msg, got %+v", snap.Messages[0].Blocks)
	}
}
