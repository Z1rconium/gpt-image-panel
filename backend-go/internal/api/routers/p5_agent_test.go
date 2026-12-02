package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	agentsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/agent"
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

func newTestAgentRouter(t *testing.T) (*AgentHandler, *http.ServeMux) {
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

	coord := coordination.NewStore(database)
	st := settingsstore.NewStore(database, cfgStore)
	gal := gallerystore.NewStore(database)
	ij := ijstore.NewStore(database, metrics)
	gj := galleryjobs.NewService(cfgStore, coord, gal, st, metrics, nil)
	vp := visionpreviews.NewService(cfgStore, metrics)
	assist := assistantsvc.NewService(cfgStore, coord, st, gal, ij, gj, vp, metrics)
	imgSvc := imagejobs.NewService(imagejobs.Dependencies{
		CfgStore: cfgStore,
		DB:       database,
		Store:    ij,
		Settings: st,
		Gallery:  gal,
		Coord:    coord,
		Metrics:  metrics,
	})
	agStore := agentstore.NewStore(database, cfgStore)
	agSvc := agentsvc.NewService(cfgStore, coord, agStore, gal, imgSvc, assist, vp, metrics)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = agSvc.WaitAdmissions(ctx)
		_ = agSvc.Shutdown(ctx)
		assist.Drain()
	})

	h := NewAgentHandler(cfgStore, agSvc)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/agent/conversations", h.ListConversations)
	mux.HandleFunc("POST /api/agent/conversations", h.CreateConversation)
	mux.HandleFunc("GET /api/agent/conversations/{conversation_id}", h.GetConversation)
	mux.HandleFunc("PATCH /api/agent/conversations/{conversation_id}", h.RenameConversation)
	mux.HandleFunc("PATCH /api/agent/conversations/{conversation_id}/branch", h.SelectBranch)
	mux.HandleFunc("DELETE /api/agent/conversations/{conversation_id}", h.DeleteConversation)
	mux.HandleFunc("POST /api/agent/conversations/{conversation_id}/turns", h.StartTurn)
	mux.HandleFunc("GET /api/agent/turns/{turn_id}", h.GetTurnStatus)
	mux.HandleFunc("POST /api/agent/turns/{turn_id}/cancel", h.CancelTurn)
	mux.HandleFunc("GET /api/agent/turns/{turn_id}/events", h.StreamTurnEvents)
	return h, mux
}

func TestAgentRoutesCRUDValidationAndSSESemantics(t *testing.T) {
	_, mux := newTestAgentRouter(t)

	// 1. Create -> 201
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/agent/conversations", bytes.NewBufferString(`{"title":"First"}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/agent/conversations=%d body=%s", rec.Code, rec.Body.String())
	}
	var conv map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &conv)
	convID, _ := conv["id"].(string)

	// 2. Get detail with invalid before_seq -> 422
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent/conversations/"+convID+"?before_seq=0", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for before_seq=0, got %d", rec.Code)
	}

	// 3. Rename -> 200
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/agent/conversations/"+convID, bytes.NewBufferString(`{"title":"Renamed"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH conversation=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Branch conflict -> 409
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/agent/conversations/"+convID+"/branch", bytes.NewBufferString(`{"selected_turn_id":null,"expected_revision":99}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for stale expected_revision, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. SSE strict `after` validation -> 422 on invalid after, 404 on valid after + invalid Last-Event-ID for missing turn
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent/turns/missing/events?after=-1", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for after=-1, got %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/agent/turns/missing/events?after=0", nil)
	req.Header.Set("Last-Event-ID", "not-a-number")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (not 422) when Last-Event-ID is invalid, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Delete -> 200 and Get -> 404
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/agent/conversations/"+convID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE conversation=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agent/conversations/"+convID, nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not found") {
		t.Fatalf("expected 404 after delete, got %d %s", rec.Code, rec.Body.String())
	}
}
