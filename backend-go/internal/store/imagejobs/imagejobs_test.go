package imagejobs

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	_ "github.com/mattn/go-sqlite3"
)

func openTestImageJobsStore(t *testing.T) (*Store, *db.DB) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "panel.db")
	masksDir := filepath.Join(dir, "masks")
	_ = os.MkdirAll(masksDir, 0o755)

	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "contracts", "schema.sql"))
	if err != nil {
		t.Fatalf("read schema.sql: %v", err)
	}
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	var cleanLines []string
	for _, line := range strings.Split(string(schemaBytes), "\n") {
		tr := strings.TrimSpace(line)
		if strings.HasPrefix(tr, "--") || (strings.HasPrefix(tr, "CREATE TABLE") && strings.Contains(tr, "gallery_entries_fts_")) {
			continue
		}
		cleanLines = append(cleanLines, line)
	}
	if _, err := rawDB.Exec(strings.Join(cleanLines, "\n")); err != nil {
		_ = rawDB.Close()
		t.Fatalf("exec schema.sql: %v", err)
	}
	_ = rawDB.Close()

	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "DATABASE_FILE":
			return dbPath, true
		case "MASKS_DIR":
			return masksDir, true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("load cfg: %v", err)
	}
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(100)
	database, err := db.Open(cfgStore, metrics, nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return NewStore(database, metrics), database
}

func TestEnqueueCapacityAndEditReservations(t *testing.T) {
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()

	wh := "https://hooks.example.com/cb"
	parent1 := &JobRecord{JobID: "job-1", Status: "queued", WebhookURL: &wh}
	_, units1, err := store.EnqueueImageJob(ctx, parent1, "edit", map[string]any{"prompt": "hi"}, 2, "p1", "Default", "/v1/images/generations", nil, 500, 1, 1, 800)
	if err != nil || len(units1) != 2 {
		t.Fatalf("enqueue job-1 failed: len=%d err=%v", len(units1), err)
	}

	// Queue full (capacity=2, 2 units queued)
	parent2 := &JobRecord{JobID: "job-2", Status: "queued"}
	_, _, err = store.EnqueueImageJob(ctx, parent2, "generation", map[string]any{"prompt": "hi"}, 1, "p1", "Default", "/v1/images/generations", nil, 0, 1, 1, 800)
	if err != ErrImageJobQueueFull {
		t.Fatalf("expected ErrImageJobQueueFull, got %v", err)
	}

	// Edit source byte limit (existing=500, max=800, requesting 400 -> full)
	parent3 := &JobRecord{JobID: "job-3", Status: "queued"}
	_, _, err = store.EnqueueImageJob(ctx, parent3, "edit", map[string]any{"prompt": "hi"}, 1, "p1", "Default", "/v1/images/generations", nil, 400, 2, 2, 800)
	if err != ErrEditSourceQueueFull {
		t.Fatalf("expected ErrEditSourceQueueFull, got %v", err)
	}

	// One-shot PopGenerateJobWebhook
	popped, err := store.PopGenerateJobWebhook(ctx, "job-1")
	if err != nil || popped != wh {
		t.Fatalf("first PopGenerateJobWebhook got (%q, %v)", popped, err)
	}
	popped2, err := store.PopGenerateJobWebhook(ctx, "job-1")
	if err != nil || popped2 != "" {
		t.Fatalf("second PopGenerateJobWebhook should be empty, got (%q, %v)", popped2, err)
	}
}

func TestClaimRenewLeaseFencingAndCheckpointRecovery(t *testing.T) {
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()

	parent := &JobRecord{JobID: "job-rec", Status: "queued"}
	_, units, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": "hi"}, 1, "p1", "Default", "/v1/images/generations", nil, 0, 4, 4, 1024)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	unitID := units[0].UnitID

	// Concurrent claims on 1 queued unit -> exactly 1 winner
	var wg sync.WaitGroup
	winners := make(chan string, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok := "tok-" + string(rune('a'+idx))
			u, cerr := store.ClaimNextImageJobUnit(ctx, "w1", tok, "2026-01-01T00:01:00Z", "2026-01-01T00:00:00Z", 4, 2, 5)
			if cerr == nil && u != nil {
				winners <- *u.ClaimToken
			}
		}(i)
	}
	wg.Wait()
	close(winners)
	var tok1 string
	winCount := 0
	for w := range winners {
		tok1 = w
		winCount++
	}
	if winCount != 1 {
		t.Fatalf("expected exactly 1 claim winner, got %d", winCount)
	}

	beforeRenew, _ := store.GetImageJobUnit(ctx, unitID)
	renewed, err := store.RenewImageJobUnitLease(ctx, unitID, tok1, "2026-01-01T00:02:00Z")
	if err != nil || !renewed {
		t.Fatalf("renew lease failed: %v %v", renewed, err)
	}
	afterRenew, _ := store.GetImageJobUnit(ctx, unitID)
	if afterRenew.UpdatedAt != beforeRenew.UpdatedAt {
		t.Fatalf("RenewImageJobUnitLease MUST NOT update updated_at: %q != %q", afterRenew.UpdatedAt, beforeRenew.UpdatedAt)
	}

	// Write checkpointed remote state under tok1
	ok, err := store.WriteImageJobUnitRemote(ctx, unitID, tok1, map[string]any{"phase": "submitted", "task_id": "t1"}, true)
	if err != nil || !ok {
		t.Fatalf("WriteImageJobUnitRemote failed: %v %v", ok, err)
	}

	// Reclaim after lease expiry ("2026-01-01T00:05:00Z") past maxAttempts=1 because checkpointed=1 & recovery_count < 5
	reclaimed, err := store.ClaimNextImageJobUnit(ctx, "w2", "tok-w2", "2026-01-01T00:06:00Z", "2026-01-01T00:05:00Z", 4, 1, 5)
	if err != nil || reclaimed == nil || *reclaimed.ClaimToken != "tok-w2" || reclaimed.RecoveryCount != 1 {
		t.Fatalf("expected checkpointed reclaim by w2, got %+v err=%v", reclaimed, err)
	}

	// Stale tok1 fenced out of progress/remote/complete/fail
	if staleProg, _ := store.UpdateImageJobUnitProgress(ctx, unitID, tok1, "stale", "stale", nil); staleProg != nil {
		t.Fatal("stale token must not update progress")
	}
	if staleRem, _ := store.WriteImageJobUnitRemote(ctx, unitID, tok1, map[string]any{"x": 1}, false); staleRem {
		t.Fatal("stale token must not overwrite remote")
	}
	if staleComp, _ := store.CompleteImageJobUnit(ctx, unitID, tok1, nil, nil, "1s", "2026-01-01T00:05:01Z", nil, nil); staleComp != nil {
		t.Fatal("stale token must not complete unit")
	}

	// Valid tok-w2 completes, parent transitions terminal, then write-once guard rejects further parent writes
	comp, err := store.CompleteImageJobUnit(ctx, unitID, "tok-w2", map[string]any{"images": []any{}}, nil, "1.0s", "2026-01-01T00:05:02Z", nil, nil)
	if err != nil || comp == nil || comp.Status != "success" {
		t.Fatalf("valid completion failed: %+v err=%v", comp, err)
	}
	finalParent, wrote, err := store.FinalizeParentJobFromUnits(ctx, "job-rec", func(cur *JobRecord, agg *UnitAggregate) *JobRecord {
		next := *cur
		next.Status = "success"
		return &next
	})
	if err != nil || !wrote || finalParent.Status != "success" {
		t.Fatalf("FinalizeParentJobFromUnits failed: wrote=%v status=%v err=%v", wrote, finalParent, err)
	}
	_, wroteAgain, err := store.FinalizeParentJobFromUnits(ctx, "job-rec", func(cur *JobRecord, agg *UnitAggregate) *JobRecord {
		next := *cur
		next.Status = "running"
		return &next
	})
	if err != nil || wroteAgain {
		t.Fatalf("terminal parent must be write-once, wroteAgain=%v err=%v", wroteAgain, err)
	}
}
