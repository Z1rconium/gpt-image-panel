package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/agentclient"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	assistantsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func seedAgentServiceEnv(t *testing.T, maxActive int) (*config.Store, *settingsstore.Store, *agentstore.Store, *gallerystore.Store, *ijstore.Store, *Service) {
	return seedAgentServiceEnvWithPool(t, maxActive)
}

func seedAgentServiceEnvWithPool(t *testing.T, maxActive int, poolOpts ...httpx.PoolOption) (*config.Store, *settingsstore.Store, *agentstore.Store, *gallerystore.Store, *ijstore.Store, *Service) {
	t.Helper()
	cfgStore, st, agStore, gal, ij, agSvc, _ := seedAgentServiceEnvWithDB(t, maxActive, poolOpts...)
	return cfgStore, st, agStore, gal, ij, agSvc
}

func seedAgentServiceEnvWithDB(t *testing.T, maxActive int, poolOpts ...httpx.PoolOption) (*config.Store, *settingsstore.Store, *agentstore.Store, *gallerystore.Store, *ijstore.Store, *Service, *db.DB) {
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
		case "MASKS_DIR":
			return filepath.Join(dir, "masks"), true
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
	if maxActive > 0 {
		cfg.AgentMaxActiveTurns = maxActive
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
	assist := assistantsvc.NewService(cfgStore, coord, st, gal, ij, gj, vp, metrics, assistantsvc.WithHTTPPool(pool))
	imgSvc := imagejobs.NewService(imagejobs.Dependencies{
		CfgStore:   cfgStore,
		DB:         database,
		Store:      ij,
		Settings:   st,
		Gallery:    gal,
		Coord:      coord,
		ClientPool: pool,
		Metrics:    metrics,
	})
	agStore := agentstore.NewStore(database, cfgStore)
	agSvc := NewService(cfgStore, coord, agStore, gal, imgSvc, assist, vp, metrics, WithHTTPPool(pool))

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = agSvc.WaitAdmissions(ctx)
		_ = agSvc.Shutdown(ctx)
		assist.Drain()
	})
	return cfgStore, st, agStore, gal, ij, agSvc, database
}

func TestTurnSearchUnicodeRuneCitationOffsets(t *testing.T) {
	_, _, agStore, _, _, agSvc := seedAgentServiceEnv(t, 4)
	ctx := context.Background()

	conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Cite"})
	if err != nil {
		t.Fatal(err)
	}
	tr, _, err := agStore.CreateTurn(ctx, conv.ID, agentstore.CreateTurnParams{
		ClientTurnID:   "cite-turn-1",
		Text:           "find tree",
		Model:          "gpt-4o",
		ImageParams:    map[string]any{"size": "auto", "quality": "auto", "output_format": "png"},
		LeaseExpiresAt: "2999-01-01T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = agStore.ClaimTurn(ctx, tr.ID, "w1", time.Now().UTC().Add(time.Minute))
	run := newRunContext(agSvc, tr, "w1", make(chan struct{}))

	if _, err := run.events.EnsureTextBlock(ctx); err != nil {
		t.Fatal(err)
	}
	// Multi-byte emoji 🌲 (4 UTF-8 bytes, 1 rune): citation range [5..9] over rune indices must slice "pine".
	raw := "Tree 🌲 pine here"
	run.search.RecordText("m1", 0, raw, run.events.CurrentTextBlockID(), run.events.CurrentTextRunes())
	if err := run.events.AddText(ctx, raw); err != nil {
		t.Fatal(err)
	}
	run.search.AddCitation(agentclient.SourceCitation{
		ItemID:       "m1",
		ContentIndex: 0,
		Title:        "Pine",
		URL:          "https://example.com/pine",
		StartIndex:   7, // after "Tree 🌲 " (5 + 1 + 1 = 7 runes!)
		EndIndex:     11,
	})
	if err := run.search.PublishSources(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := run.events.Persist(ctx); err != nil {
		t.Fatal(err)
	}
	blks := run.events.BlocksSnapshot()
	var srcBlk map[string]any
	for _, b := range blks {
		if b["type"] == "sources" {
			srcBlk = b
		}
	}
	if srcBlk == nil {
		t.Fatal("expected sources block")
	}
	b, _ := json.Marshal(srcBlk["sources"])
	var srcs []map[string]any
	_ = json.Unmarshal(b, &srcs)
	if len(srcs) != 1 || srcs[0]["excerpt"] != "pine" || int(srcs[0]["start_index"].(float64)) != 7 || int(srcs[0]["end_index"].(float64)) != 11 {
		t.Fatalf("expected rune-indexed excerpt 'pine' [7..11], got %+v", srcs)
	}
}

func TestStartTurnReplayFirstEvenWhenCapacityFull(t *testing.T) {
	_, st, agStore, _, _, agSvc := seedAgentServiceEnv(t, 1)
	ctx := context.Background()

	_ = st.SavePromptOptimizerSettings(ctx, settingsstore.PromptOptimizerSettings{
		Enabled:        true,
		APIURL:         "https://api.example.com/v1/responses",
		APIKey:         "sk-opt",
		Model:          "gpt-4o",
		TimeoutSeconds: 10,
	})
	_ = st.SaveAIAssistantSettings(ctx, settingsstore.AIAssistantSettings{
		Enabled:            true,
		AgentEnabled:       true,
		AgentModel:         "gpt-4o",
		AgentMaxToolRounds: 2,
	})

	conv, err := agSvc.CreateConversation(ctx, agentschema.AgentConversationCreateRequest{Title: "Replay"})
	if err != nil {
		t.Fatal(err)
	}
	tr, _, err := agStore.CreateTurn(ctx, conv.ID, agentstore.CreateTurnParams{
		ClientTurnID:   "replay-turn-1",
		Text:           "hello",
		Model:          "gpt-4o",
		ImageParams:    map[string]any{"size": "auto", "quality": "auto", "output_format": "png"},
		LeaseExpiresAt: "2999-01-01T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate active turn occupying capacity 1/1
	agSvc.mu.Lock()
	agSvc.activeTurns["other-active"] = true
	agSvc.mu.Unlock()

	acc, err := agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "replay-turn-1",
		Text:         "hello",
		Action:       "continue",
	})
	if err != nil || !acc.Replayed || acc.TurnID != tr.ID {
		t.Fatalf("expected idempotent replay under full capacity, got acc=%+v err=%v", acc, err)
	}

	_, err = agSvc.StartTurn(ctx, conv.ID, agentschema.AgentTurnRequest{
		ClientTurnID: "new-turn-blocked",
		Text:         "hello",
		Action:       "continue",
	})
	var domErr *coreerrors.DomainError
	if !errors.As(err, &domErr) || domErr.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for non-replay when full, got %v", err)
	}
}
