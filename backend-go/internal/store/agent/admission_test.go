package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
)

func admissionTurnParams(clientTurnID, clientIP string) CreateTurnParams {
	return CreateTurnParams{
		ClientTurnID:   clientTurnID,
		Text:           "hello",
		Model:          "gpt-4o",
		ImageParams:    map[string]any{"size": "auto", "quality": "auto", "output_format": "png"},
		LeaseExpiresAt: "2999-01-01T00:00:00Z",
		Action:         "continue",
		ClientIP:       clientIP,
	}
}

func TestAgentAdmissionRateLimitReplayAndDeletionPersistence(t *testing.T) {
	st, _, _ := seedAgentStoreTest(t)
	next := *st.cfgStore.Load()
	next.AgentMaxTurnsPerIPPerMinute = 2
	next.AgentMaxTrackedImageCostUSDPerDay = 0
	st.cfgStore.Swap(&next)
	ctx := context.Background()
	const clientIP = "203.0.113.10"

	var firstConversationID string
	for idx := 0; idx < 2; idx++ {
		conv, err := st.CreateConversation(ctx, fmt.Sprintf("rate-%d", idx))
		if err != nil {
			t.Fatal(err)
		}
		if idx == 0 {
			firstConversationID = conv.ID
		}
		if _, created, err := st.CreateTurn(ctx, conv.ID, admissionTurnParams(fmt.Sprintf("turn-%d", idx), clientIP)); err != nil || !created {
			t.Fatalf("admission %d: created=%v err=%v", idx, created, err)
		}
	}
	conv, err := st.CreateConversation(ctx, "rate-overflow")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateTurn(ctx, conv.ID, admissionTurnParams("turn-overflow", clientIP)); !errors.Is(err, ErrAdmissionRateLimit) {
		t.Fatalf("overflow error = %v, want ErrAdmissionRateLimit", err)
	}

	// Idempotent replay is checked before admission and remains available.
	firstConv, err := st.GetConversation(ctx, firstConversationID)
	if err != nil {
		t.Fatal(err)
	}
	replayed, created, err := st.CreateTurn(ctx, firstConv.ID, admissionTurnParams("turn-0", clientIP))
	if err != nil || created || replayed == nil {
		t.Fatalf("replay after limit: turn=%v created=%v err=%v", replayed, created, err)
	}

	// Deleting conversation history must not erase the admission ledger.
	if deleted, err := st.DeleteConversation(ctx, firstConversationID); err != nil || !deleted {
		t.Fatalf("delete conversation: deleted=%v err=%v", deleted, err)
	}
	afterDelete, err := st.CreateConversation(ctx, "rate-after-delete")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateTurn(ctx, afterDelete.ID, admissionTurnParams("turn-after-delete", clientIP)); !errors.Is(err, ErrAdmissionRateLimit) {
		t.Fatalf("deletion bypassed rate limit: %v", err)
	}
}

func TestAgentAdmissionRateLimitIsAtomicAcrossStores(t *testing.T) {
	st, _, database := seedAgentStoreTest(t)
	next := *st.cfgStore.Load()
	next.AgentMaxTurnsPerIPPerMinute = 3
	next.AgentMaxTrackedImageCostUSDPerDay = 0
	st.cfgStore.Swap(&next)
	other := NewStore(database, st.cfgStore)
	ctx := context.Background()
	const workers = 8
	conversationIDs := make([]string, workers)
	for idx := range conversationIDs {
		conv, err := st.CreateConversation(ctx, fmt.Sprintf("concurrent-%d", idx))
		if err != nil {
			t.Fatal(err)
		}
		conversationIDs[idx] = conv.ID
	}

	var succeeded atomic.Int32
	var limited atomic.Int32
	var wg sync.WaitGroup
	for idx := 0; idx < workers; idx++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store := st
			if idx%2 == 1 {
				store = other
			}
			_, created, err := store.CreateTurn(ctx, conversationIDs[idx], admissionTurnParams(fmt.Sprintf("concurrent-turn-%d", idx), "203.0.113.11"))
			switch {
			case err == nil && created:
				succeeded.Add(1)
			case errors.Is(err, ErrAdmissionRateLimit):
				limited.Add(1)
			default:
				t.Errorf("unexpected admission result: created=%v err=%v", created, err)
			}
		}()
	}
	wg.Wait()
	if succeeded.Load() != 3 || limited.Load() != workers-3 {
		t.Fatalf("succeeded=%d limited=%d, want 3 and %d", succeeded.Load(), limited.Load(), workers-3)
	}
}

func TestAgentAdmissionCostTriggersSurviveCorrectionsAndDeletion(t *testing.T) {
	st, _, database := seedAgentStoreTest(t)
	next := *st.cfgStore.Load()
	next.AgentMaxTurnsPerIPPerMinute = 0
	next.AgentMaxTrackedImageCostUSDPerDay = 1
	st.cfgStore.Swap(&next)
	ctx := context.Background()
	const clientIP = "203.0.113.12"
	conv, err := st.CreateConversation(ctx, "cost")
	if err != nil {
		t.Fatal(err)
	}
	turn, created, err := st.CreateTurn(ctx, conv.ID, admissionTurnParams("cost-turn", clientIP))
	if err != nil || !created {
		t.Fatalf("create cost turn: created=%v err=%v", created, err)
	}
	now := utils.UTCNow(time.Now().UTC())
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO generate_jobs (job_id, status, created_at, updated_at, agent_turn_id) VALUES ('cost-job', 'queued', ?, ?, ?)`,
			now, now, turn.ID,
		); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `
			INSERT INTO image_job_units (
				unit_id, parent_job_id, operation, unit_index, status, request_json,
				created_at, updated_at, cost_json
			) VALUES ('cost-unit', 'cost-job', 'generation', 0, 'queued', '{}', ?, ?, ?)`,
			now, now, `{"estimated_cost_usd":0.75}`,
		)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	readCost := func() float64 {
		t.Helper()
		var cost float64
		if err := database.Read(ctx, func(conn *sql.Conn) error {
			return conn.QueryRowContext(ctx, `SELECT tracked_cost_usd FROM agent_admission_ledger WHERE turn_id = ?`, turn.ID).Scan(&cost)
		}); err != nil {
			t.Fatal(err)
		}
		return cost
	}
	if got := readCost(); got != 0.75 {
		t.Fatalf("insert trigger cost = %v, want 0.75", got)
	}
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		// Parent projections must not be counted a second time.
		if _, err := conn.ExecContext(ctx, `UPDATE generate_jobs SET cost_json = ? WHERE job_id = 'cost-job'`, `{"estimated_cost_usd":0.75}`); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `UPDATE image_job_units SET cost_json = ? WHERE unit_id = 'cost-unit'`, `{"estimated_cost_usd":0.25}`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := readCost(); got != 0.25 {
		t.Fatalf("corrected unit cost = %v, want 0.25 without parent double count", got)
	}
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `DELETE FROM image_job_units WHERE unit_id = 'cost-unit'`); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `DELETE FROM generate_jobs WHERE job_id = 'cost-job'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := readCost(); got != 0.25 {
		t.Fatalf("deletion erased tracked cost: %v", got)
	}

	next = *st.cfgStore.Load()
	next.AgentMaxTrackedImageCostUSDPerDay = 0.20
	st.cfgStore.Swap(&next)
	otherConv, err := st.CreateConversation(ctx, "cost-overflow")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateTurn(ctx, otherConv.ID, admissionTurnParams("cost-overflow-turn", clientIP)); !errors.Is(err, ErrAdmissionCostLimit) {
		t.Fatalf("cost overflow error = %v, want ErrAdmissionCostLimit", err)
	}
}

func TestAdmissionRetentionAndDisabledLimits(t *testing.T) {
	st, _, database := seedAgentStoreTest(t)
	ctx := context.Background()
	cfg := st.cfgStore.Load().Clone()
	cfg.AgentMaxTurnsPerIPPerMinute = 0
	cfg.AgentMaxTrackedImageCostUSDPerDay = 0
	st.cfgStore.Swap(cfg)
	conv, err := st.CreateConversation(ctx, "unlimited")
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := st.CreateTurn(ctx, conv.ID, admissionTurnParams("no-ledger", "203.0.113.20")); err != nil || !created {
		t.Fatalf("disabled admission: created=%v err=%v", created, err)
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	st.nowFn = func() time.Time { return now }
	cutoff := now.Add(-24 * time.Hour)
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		var count int
		if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM agent_admission_ledger").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("disabled limits recorded %d IPs", count)
		}
		_, err := conn.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (
			SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < ?
		) INSERT INTO agent_admission_ledger (turn_id, client_ip, created_at)
			SELECT n, '203.0.113.20', ? FROM seq
			UNION ALL SELECT 'recent', '203.0.113.21', ?`,
			admissionPurgeBatch+1, utils.UTCNow(cutoff), utils.UTCNow(cutoff.Add(time.Microsecond)))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{admissionPurgeBatch, 1, 0} {
		if got, err := st.PurgeExpiredAdmissions(ctx); err != nil || got != want {
			t.Fatalf("cleanup deleted %d, want %d, error %v", got, want, err)
		}
	}
	now = now.Add(time.Microsecond)
	if got, err := st.PurgeExpiredAdmissions(ctx); err != nil || got != 1 {
		t.Fatalf("remaining row at expiry: deleted %d, error %v", got, err)
	}
}
