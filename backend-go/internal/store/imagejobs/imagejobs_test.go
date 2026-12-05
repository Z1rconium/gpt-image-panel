package imagejobs

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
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

func TestAggregateProjectionMatchesFullUnitRead(t *testing.T) {
	t.Parallel()
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()

	parent := &JobRecord{JobID: "job-agg", Status: "queued"}
	_, units, err := store.EnqueueImageJob(ctx, parent, "edit", map[string]any{"prompt": "hi"}, 3, "p1", "Default", "/v1/images/generations", nil, 0, 10, 10, 800)
	if err != nil || len(units) != 3 {
		t.Fatalf("enqueue job-agg: len=%d err=%v", len(units), err)
	}

	resultJSON := `{"images":[{"image_id":"img-1","image_url":"/api/images/img-1.png","image_width":1024,"image_height":1024,"completed_at":"2026-01-01T00:00:01+00:00"}]}`
	sourcesJSON := `[{"role":"mask","coverage":0.42}]`
	now := "2026-01-01T00:00:02+00:00"
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		stmts := []struct {
			sql  string
			args []any
		}{
			{`UPDATE image_job_units SET status='success', stage='completed', result_json=?, stage_timings_json='{"waiting_for_api":1.5}',
				usage_json='{"input_tokens":10,"output_tokens":20,"total_tokens":30,"available":true}', cost_json='{"currency":"usd","estimated_cost_usd":0.5,"complete":true}',
				duration='1.20s', started_at=?, completed_at=?, edit_sources_json=?
				WHERE unit_id=?`,
				[]any{resultJSON, now, now, sourcesJSON, units[0].UnitID}},
			{`UPDATE image_job_units SET status='error', error='boom', message='failed', completed_at=?, edit_sources_json=?
				WHERE unit_id=?`,
				[]any{now, sourcesJSON, units[1].UnitID}},
			{`UPDATE image_job_units SET status='running', stage='waiting_for_api' WHERE unit_id=?`,
				[]any{units[2].UnitID}},
		}
		for _, st := range stmts {
			if _, err := conn.ExecContext(ctx, st.sql, st.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed units: %v", err)
	}

	projected, err := store.AggregateImageJobUnits(ctx, "job-agg")
	if err != nil {
		t.Fatalf("AggregateImageJobUnits: %v", err)
	}
	fullUnits, err := store.GetUnitsForParent(ctx, "job-agg")
	if err != nil {
		t.Fatalf("GetUnitsForParent: %v", err)
	}
	full := aggregateUnits(fullUnits)

	if projected.Total != full.Total || projected.Completed != full.Completed ||
		projected.SuccessCount != full.SuccessCount || projected.FailureCount != full.FailureCount ||
		projected.RunningCount != full.RunningCount || projected.QueuedCount != full.QueuedCount ||
		projected.AllTerminal != full.AllTerminal {
		t.Fatalf("counters differ: projected=%+v full=%+v", projected, full)
	}
	if len(projected.Images) != len(full.Images) || projected.Images[0].ImageID != full.Images[0].ImageID {
		t.Fatalf("images differ: projected=%+v full=%+v", projected.Images, full.Images)
	}
	if len(projected.Failures) != len(full.Failures) || projected.Failures[0].UnitIndex != full.Failures[0].UnitIndex {
		t.Fatalf("failures differ: projected=%+v full=%+v", projected.Failures, full.Failures)
	}
	if projected.Failures[0].Error == nil || *projected.Failures[0].Error != "boom" {
		t.Fatalf("failure error not projected: %+v", projected.Failures[0])
	}
	if projected.StageTimings["waiting_for_api"] != full.StageTimings["waiting_for_api"] {
		t.Fatalf("stage timings differ: projected=%+v full=%+v", projected.StageTimings, full.StageTimings)
	}
	if projected.Usage == nil || full.Usage == nil || projected.Usage.TotalTokens == nil || full.Usage.TotalTokens == nil ||
		*projected.Usage.TotalTokens != *full.Usage.TotalTokens {
		t.Fatalf("usage differs: projected=%+v full=%+v", projected.Usage, full.Usage)
	}
	if projected.Cost == nil || full.Cost == nil || *projected.Cost.EstimatedCostUSD != *full.Cost.EstimatedCostUSD {
		t.Fatalf("cost differs: projected=%+v full=%+v", projected.Cost, full.Cost)
	}
	for i := range full.Units {
		if projected.Units[i].UnitIndex != full.Units[i].UnitIndex || projected.Units[i].Status != full.Units[i].Status {
			t.Fatalf("unit %d differs: projected=%+v full=%+v", i, projected.Units[i], full.Units[i])
		}
	}

	if active, err := store.HasActiveImageJobUnits(ctx, "job-agg"); err != nil || !active {
		t.Fatalf("HasActiveImageJobUnits=(%v,%v) want true while one unit runs", active, err)
	}
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE image_job_units SET status='success' WHERE parent_job_id='job-agg' AND status='running'`)
		return err
	}); err != nil {
		t.Fatalf("finish last unit: %v", err)
	}
	if active, err := store.HasActiveImageJobUnits(ctx, "job-agg"); err != nil || active {
		t.Fatalf("HasActiveImageJobUnits=(%v,%v) want false once every unit is terminal", active, err)
	}

	parentRow, combined, err := store.GetGenerateJobWithUnitAggregate(ctx, "job-agg")
	if err != nil || parentRow == nil || combined == nil {
		t.Fatalf("GetGenerateJobWithUnitAggregate=(%v,%v,%v)", parentRow, combined, err)
	}
	// The combined read runs after the last unit landed, so it must match a fresh aggregation.
	refreshed, err := store.AggregateImageJobUnits(ctx, "job-agg")
	if err != nil {
		t.Fatalf("AggregateImageJobUnits after completion: %v", err)
	}
	if combined.Total != refreshed.Total || combined.SuccessCount != refreshed.SuccessCount || !combined.AllTerminal {
		t.Fatalf("combined aggregate differs: %+v vs %+v", combined, refreshed)
	}
}

func TestListGenerateJobsOffsetAndKeysetParity(t *testing.T) {
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()

	for _, id := range []string{"job-a", "job-b", "job-c", "job-d", "job-e"} {
		parent := &JobRecord{JobID: id, Status: "queued"}
		if _, _, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": id}, 1, "p1", "Default", "/v1/images/generations", nil, 0, 1, 10, 800); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}

	full, err := store.ListGenerateJobs(ctx, nil, 0, 0, "", "")
	if err != nil {
		t.Fatalf("list full: %v", err)
	}
	if len(full) != 5 {
		t.Fatalf("expected 5 jobs, got %d", len(full))
	}
	ids := func(recs []*JobRecord) []string {
		out := make([]string, len(recs))
		for i, r := range recs {
			out[i] = r.JobID
		}
		return out
	}
	want := ids(full)

	for offset := 0; offset <= 6; offset++ {
		got, err := store.ListGenerateJobs(ctx, nil, 2, offset, "", "")
		if err != nil {
			t.Fatalf("list offset=%d: %v", offset, err)
		}
		hi := min(offset+2, len(want))
		exp := []string{}
		if offset < len(want) {
			exp = want[offset:hi]
		}
		if strings.Join(ids(got), ",") != strings.Join(exp, ",") {
			t.Fatalf("offset=%d want %v got %v", offset, exp, ids(got))
		}
	}

	// A keyset cursor must stay byte-identical to the tail of the unpaged
	// listing, and a cursor combined with an offset keeps discarding rows after
	// the cursor (offset is relative to the cursor, not to the whole table).
	for _, tc := range []struct {
		offset int
		want   []string
	}{
		{0, want[1:3]},
		{1, want[2:4]},
	} {
		cursor, err := store.ListGenerateJobs(ctx, nil, 2, tc.offset, full[0].UpdatedAt, full[0].JobID)
		if err != nil {
			t.Fatalf("keyset list offset=%d: %v", tc.offset, err)
		}
		if strings.Join(ids(cursor), ",") != strings.Join(tc.want, ",") {
			t.Fatalf("keyset offset=%d want %v got %v", tc.offset, tc.want, ids(cursor))
		}
	}
}

func TestGenerateJobHistoryCleanupDeletesChildren(t *testing.T) {
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()

	for _, id := range []string{"job-a", "job-b", "job-c"} {
		parent := &JobRecord{JobID: id, Status: "queued"}
		if _, _, err := store.EnqueueImageJob(ctx, parent, "edit", map[string]any{"prompt": id}, 1, "p1", "Default", "/v1/images/generations", nil, 64, 1, 10, 800); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}
	countRows := func(query string) int {
		var n int
		if err := database.Read(ctx, func(conn *sql.Conn) error {
			return conn.QueryRowContext(ctx, query).Scan(&n)
		}); err != nil {
			t.Fatalf("count %q: %v", query, err)
		}
		return n
	}
	if got := countRows(`SELECT COUNT(*) FROM edit_source_reservations`); got != 3 {
		t.Fatalf("expected 3 reservations, got %d", got)
	}

	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE generate_jobs SET status = 'success'`)
		return err
	}); err != nil {
		t.Fatalf("mark terminal: %v", err)
	}

	deleted, err := store.ClearGenerateJobHistory(ctx)
	if err != nil {
		t.Fatalf("clear history: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("expected 3 deleted jobs, got %d", deleted)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM generate_jobs`,
		`SELECT COUNT(*) FROM image_job_units`,
		`SELECT COUNT(*) FROM edit_source_reservations`,
	} {
		if got := countRows(q); got != 0 {
			t.Fatalf("%s: expected 0, got %d", q, got)
		}
	}
}

func TestTrimGenerateJobsCascadesUnits(t *testing.T) {
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()

	for i := range 6 {
		id := "job-" + string(rune('a'+i))
		parent := &JobRecord{JobID: id, Status: "queued"}
		if _, _, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": id}, 2, "p1", "Default", "/v1/images/generations", nil, 0, 0, 20, 800); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}
	if err := database.WriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE generate_jobs SET status = 'success'`)
		return err
	}); err != nil {
		t.Fatalf("mark terminal: %v", err)
	}

	if err := store.TrimGenerateJobs(ctx, 2); err != nil {
		t.Fatalf("trim: %v", err)
	}
	var jobs, units int
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM generate_jobs`).Scan(&jobs); err != nil {
			return err
		}
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM image_job_units`).Scan(&units)
	}); err != nil {
		t.Fatalf("count: %v", err)
	}
	if jobs != 2 || units != 4 {
		t.Fatalf("expected 2 jobs / 4 units, got %d / %d", jobs, units)
	}
}

func TestClaimImageJobUnitsBatchHonoursLimitAndOrder(t *testing.T) {
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()
	now := utils.UTCNow(time.Now().UTC())
	lease := utils.UTCNow(time.Now().UTC().Add(2 * time.Minute))

	// Two parents, ten queued units total.
	for _, id := range []string{"job-a", "job-b"} {
		parent := &JobRecord{JobID: id, Status: "queued"}
		if _, _, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": id}, 5, "p1", "Default", "/v1/images/generations", nil, 0, 0, 20, 800); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}

	// runningLimit caps the batch below the requested slots.
	claimed, err := store.ClaimImageJobUnits(ctx, "worker-1", "tok-1", lease, now, 10, 3, 2, ImageJobUnitMaxRecoveries)
	if err != nil {
		t.Fatalf("batch claim: %v", err)
	}
	if len(claimed) != 3 {
		t.Fatalf("expected 3 claimed units (running limit), got %d", len(claimed))
	}
	for _, u := range claimed {
		if u.Status != "running" || u.ClaimToken == nil || *u.ClaimToken != "tok-1" {
			t.Fatalf("unit %s not claimed under token: %+v", u.UnitID, u)
		}
	}

	// The DB-side guard must stop further claims at the running limit.
	again, err := store.ClaimImageJobUnits(ctx, "worker-1", "tok-2", lease, now, 5, 3, 2, ImageJobUnitMaxRecoveries)
	if err != nil {
		t.Fatalf("second batch claim: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("expected no claims past the running limit, got %d", len(again))
	}

	// Raising the limit claims the remainder.
	rest, err := store.ClaimImageJobUnits(ctx, "worker-2", "tok-3", lease, now, 10, 10, 2, ImageJobUnitMaxRecoveries)
	if err != nil {
		t.Fatalf("third batch claim: %v", err)
	}
	if len(rest) != 7 {
		t.Fatalf("expected the remaining 7 units, got %d", len(rest))
	}

	var running int
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM image_job_units WHERE status = 'running'`).Scan(&running)
	}); err != nil {
		t.Fatalf("count running: %v", err)
	}
	if running != 10 {
		t.Fatalf("expected 10 running units, got %d", running)
	}
}

func TestClaimImageJobUnitsDoesNotExceedRunningLimitWhenPartiallyOccupied(t *testing.T) {
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()
	now := utils.UTCNow(time.Now().UTC())
	lease := utils.UTCNow(time.Now().UTC().Add(2 * time.Minute))

	parent := &JobRecord{JobID: "job-partial", Status: "queued"}
	if _, _, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": "p"}, 7, "p1", "Default", "/v1/images/generations", nil, 0, 0, 20, 800); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// Simulate 2 units already running on another worker.
	first, err := store.ClaimImageJobUnits(ctx, "worker-1", "tok-1", lease, now, 2, 3, 2, ImageJobUnitMaxRecoveries)
	if err != nil || len(first) != 2 {
		t.Fatalf("initial claim=(%d, %v), want 2", len(first), err)
	}

	// Requesting limit=5 with runningLimit=3 while 2 are active must only claim 1 unit (total=3).
	second, err := store.ClaimImageJobUnits(ctx, "worker-2", "tok-2", lease, now, 5, 3, 2, ImageJobUnitMaxRecoveries)
	if err != nil {
		t.Fatalf("partial claim: %v", err)
	}
	if len(second) != 1 {
		t.Fatalf("expected exactly 1 claimed unit to respect runningLimit=3, got %d", len(second))
	}

	var running int
	if err := database.Read(ctx, func(conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM image_job_units WHERE status = 'running'`).Scan(&running)
	}); err != nil {
		t.Fatalf("count running: %v", err)
	}
	if running != 3 {
		t.Fatalf("expected 3 running units, got %d", running)
	}
}
