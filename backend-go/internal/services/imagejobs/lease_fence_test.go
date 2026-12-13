package imagejobs

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func strPtr(v string) *string { return &v }

// seedGenerationPreset points the default preset at api.example.com, which the
// test pool rewrites onto the local fake upstream.
func seedGenerationPreset(t *testing.T, svc *Service) {
	t.Helper()
	ctx := context.Background()
	now := utils.UTCNow(time.Now().UTC())
	err := svc.db.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO api_presets (id, name, api_url, api_key, api_path, default_model, default_response_format, supports_mask, prompt_guard, provider_kind, position, created_at, updated_at)
			VALUES ('default', 'Default', 'https://api.example.com', 'sk-test', '/v1/images/generations', 'gpt-image-2', 'url', 0, 0, 'openai', 0, ?, ?)
			ON CONFLICT(id) DO UPDATE SET api_url = excluded.api_url, api_key = excluded.api_key, updated_at = excluded.updated_at`,
			now, now,
		)
		return err
	})
	if err != nil {
		t.Fatalf("seed preset: %v", err)
	}
	svc.settings.InvalidateCachedSettings()
}

// enqueueGenerationJob creates one queued parent job with n units.
func enqueueGenerationJob(t *testing.T, svc *Service, jobID string, n int, webhookURL string) {
	t.Helper()
	ctx := context.Background()
	now := utils.UTCNow(time.Now().UTC())
	op := "generation"
	rec := &ijstore.JobRecord{
		JobID: jobID, Status: "queued", Operation: &op, N: &n,
		APIPresetID: strPtr("default"), WebhookURL: strPtr(webhookURL),
		CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := svc.store.EnqueueImageJob(ctx, rec, op, map[string]any{"prompt": "sunset", "n": n}, n, "default", "Default", "/v1/images/generations", nil, 0, 4, 10, 0); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
}

// TestLeaseLossDuringSettleKeepsSingleOwner reproduces the P1-1 scenario: a
// worker is blocked in post-processing when its lease is shortened and another
// instance claims the unit. The stale worker must abandon without publishing,
// the fence must reject its late commit, and the new owner's commit is the
// only effective result; the parent settles once with one webhook delivery.
func TestLeaseLossDuringSettleKeepsSingleOwner(t *testing.T) {
	pngB := makeTinyPNGBytes(t, color.RGBA{R: 120, G: 80, B: 200, A: 255})
	pngB64 := base64.StdEncoding.EncodeToString(pngB)

	var upstreamCalls atomic.Int32
	var webhookCalls atomic.Int32
	hookHit := make(chan struct{}, 4)

	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/images/generations":
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"b64_json": pngB64}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/hook":
			if webhookCalls.Add(1) == 1 {
				hookHit <- struct{}{}
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeSrv.Close()

	svc, database, _, _ := newTestImageJobsServiceWithPool(t, nil, httpx.WithTestOrigins(fakeSrv.URL, fakeSrv.URL))
	seedGenerationPreset(t, svc)
	enqueueGenerationJob(t, svc, "j-fence", 1, "https://hooks.example.com/hook")

	// Fault-injection hook: block the FIRST settlement until released, but
	// wake early when the lifecycle context is cancelled (lease lost). The
	// new owner's settlement must not block again.
	settleBlocked := make(chan struct{}, 1)
	releaseSettle := make(chan struct{})
	var hookArmed atomic.Bool
	hookArmed.Store(true)
	svc.settleBlockHook = func(ctx context.Context) {
		if !hookArmed.CompareAndSwap(true, false) {
			return
		}
		select {
		case settleBlocked <- struct{}{}:
		default:
		}
		select {
		case <-releaseSettle:
		case <-ctx.Done():
		}
	}

	// Worker A claims and runs the unit through the normal execution path, so
	// the blocked settle holds its lease while the fault is injected.
	units, err := svc.store.ClaimImageJobUnits(context.Background(), "worker-a", newClaimTokenHex(), ImageUnitLeaseExpiresAt(nil), utils.UTCNow(time.Now().UTC()), 1, 4, 2, ijstore.ImageJobUnitMaxRecoveries)
	if err != nil || len(units) != 1 {
		t.Fatalf("claim: units=%d err=%v", len(units), err)
	}
	unitA := units[0]

	doneA := make(chan error, 1)
	go func() { doneA <- svc.RunClaimedImageUnit(context.Background(), unitA, "worker-a") }()

	select {
	case <-settleBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("settlement never reached the blocked commit phase")
	}

	// Fault injection: shorten the lease and let another instance claim the
	// expired unit while worker A is stuck in post-processing. The steal
	// replaces the claim token, so worker A's next renewal reports the loss.
	stolenToken := newClaimTokenHex()
	err = database.WriteTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(),
			`UPDATE image_job_units SET claim_token = ?, claimed_by = 'worker-b', claim_expires_at = ? WHERE unit_id = ?`,
			stolenToken, ImageUnitLeaseExpiresAt(nil), unitA.UnitID,
		)
		return err
	})
	if err != nil {
		t.Fatalf("steal claim: %v", err)
	}

	// Release the hook so the stale worker resumes and its late commit hits
	// the claim fence inside the write transaction.
	close(releaseSettle)

	select {
	case <-doneA:
	case <-time.After(5 * time.Second):
		t.Fatal("stale worker never returned after losing the lease")
	}

	// Worker A must not have published anything: the claim fence rejects the
	// late commit inside the write transaction.
	var (
		unitStatus string
		unitToken  sql.NullString
	)
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(),
			`SELECT status, claim_token FROM image_job_units WHERE unit_id = ?`, unitA.UnitID,
		).Scan(&unitStatus, &unitToken)
	}); err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if unitStatus == "success" {
		t.Fatalf("stale worker committed a result after losing the claim (status=%s)", unitStatus)
	}
	if !unitToken.Valid || unitToken.String != stolenToken {
		t.Fatalf("claim owner changed unexpectedly: token=%v", unitToken)
	}

	// The new owner settles the same logical image; its fenced commit is the
	// only one that lands.
	unitB, err := svc.store.GetImageJobUnit(context.Background(), unitA.UnitID)
	if err != nil || unitB == nil {
		t.Fatalf("load unit for new owner: %v", err)
	}
	if unitB.ClaimToken == nil || *unitB.ClaimToken != stolenToken {
		t.Fatalf("unit claim token mismatch: %+v", unitB.ClaimToken)
	}
	if err := svc.RunClaimedImageUnit(context.Background(), unitB, "worker-b"); err != nil {
		t.Fatalf("new owner run: %v", err)
	}

	// At most one effective result per logical image.
	var rows int
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM gallery_entries`).Scan(&rows)
	}); err != nil {
		t.Fatalf("count gallery rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("expected exactly 1 gallery entry, got %d", rows)
	}
	var finalStatus, resultJSON string
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(),
			`SELECT status, result_json FROM image_job_units WHERE unit_id = ?`, unitA.UnitID,
		).Scan(&finalStatus, &resultJSON)
	}); err != nil {
		t.Fatalf("read final unit: %v", err)
	}
	if finalStatus != "success" {
		t.Fatalf("unit status after new owner commit: %s", finalStatus)
	}
	if !strings.Contains(resultJSON, "image_id") {
		t.Fatalf("result payload missing image reference: %s", resultJSON)
	}

	// Parent settles to a terminal state with the webhook delivered once.
	if _, err := svc.AggregateParentImageJob(context.Background(), "j-fence", true); err != nil {
		t.Fatalf("aggregate parent: %v", err)
	}
	var parentStatus string
	if err := database.Read(context.Background(), func(conn *sql.Conn) error {
		return conn.QueryRowContext(context.Background(),
			`SELECT status FROM generate_jobs WHERE job_id = ?`, "j-fence",
		).Scan(&parentStatus)
	}); err != nil {
		t.Fatalf("read parent: %v", err)
	}
	if ijstore.ActiveStatuses[parentStatus] {
		t.Fatalf("parent still active after all units terminal: %s", parentStatus)
	}
	select {
	case <-hookHit:
	case <-time.After(5 * time.Second):
		t.Fatal("webhook never delivered")
	}
	if got := webhookCalls.Load(); got != 1 {
		t.Fatalf("webhook delivered %d times, want exactly 1", got)
	}
	if got := upstreamCalls.Load(); got != 2 {
		t.Fatalf("upstream called %d times, want 2 (one per claim; the stale owner's attempt was abandoned before any commit)", got)
	}
}
