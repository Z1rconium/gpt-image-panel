package imagejobs

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

func openBenchImageJobsStore(b *testing.B) (*Store, *db.DB, *observability.MetricsStore) {
	b.Helper()
	dir := b.TempDir()
	dbPath := filepath.Join(dir, "panel.db")
	masksDir := filepath.Join(dir, "masks")
	_ = os.MkdirAll(masksDir, 0o755)

	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "contracts", "schema.sql"))
	if err != nil {
		b.Fatalf("read schema.sql: %v", err)
	}
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		b.Fatalf("open raw sqlite: %v", err)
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
		b.Fatalf("exec schema.sql: %v", err)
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
		b.Fatalf("load cfg: %v", err)
	}
	cfgStore := config.NewStore(cfg)
	metrics := observability.NewMetricsStore(128)
	database, err := db.Open(cfgStore, metrics, nil)
	if err != nil {
		b.Fatalf("open db: %v", err)
	}
	b.Cleanup(func() { _ = database.Close() })
	return NewStore(database, metrics), database, metrics
}

func setupRunningUnits(t testing.TB, store *Store, count int) ([]string, []string) {
	t.Helper()
	ctx := context.Background()
	parent := &JobRecord{JobID: "job-batch", Status: "queued"}
	_, units, err := store.EnqueueImageJob(ctx, parent, "generation", map[string]any{"prompt": "hi"}, count, "p1", "Default", "/v1/images/generations", nil, 0, count+10, count+10, 4096)
	if err != nil {
		t.Fatalf("enqueue %d units: %v", count, err)
	}
	unitIDs := make([]string, 0, len(units))
	tokens := make([]string, 0, len(units))
	for i := 0; i < len(units); i++ {
		tok := fmt.Sprintf("tok-%d", i)
		claimed, err := store.ClaimNextImageJobUnit(ctx, "w-batch", tok, "2099-01-01T00:00:00Z", "2026-01-01T00:00:00Z", count+10, 2, 5)
		if err != nil || claimed == nil {
			t.Fatalf("claim unit %d failed: claimed=%v err=%v", i, claimed, err)
		}
		unitIDs = append(unitIDs, claimed.UnitID)
		tokens = append(tokens, tok)
	}
	return unitIDs, tokens
}

func TestProgressBatcherCoalescesConcurrentUnits(t *testing.T) {
	t.Parallel()
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()

	const unitCount = 8
	unitIDs, tokens := setupRunningUnits(t, store, unitCount)
	beforeTxns := store.metrics.Snapshot().Counters["sqlite.write_txn"]

	startCh := make(chan struct{})
	var readyWg sync.WaitGroup
	readyWg.Add(unitCount)
	var wg sync.WaitGroup
	errs := make(chan error, unitCount)
	for i := 0; i < unitCount; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			readyWg.Done()
			<-startCh
			exp := "2099-01-01T01:00:00Z"
			rec, err := store.UpdateImageJobUnitProgressBatched(ctx, unitIDs[idx], tokens[idx], "generating", fmt.Sprintf("step-%d", idx), &exp)
			if err != nil {
				errs <- err
				return
			}
			if rec == nil || rec.Stage == nil || *rec.Stage != "generating" || rec.Message == nil || *rec.Message != fmt.Sprintf("step-%d", idx) {
				errs <- fmt.Errorf("unexpected record for unit %d: %+v", idx, rec)
			}
		}(i)
	}
	readyWg.Wait()
	close(startCh)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	snap := store.metrics.Snapshot()
	txnsUsed := snap.Counters["sqlite.write_txn"] - beforeTxns
	if txnsUsed >= unitCount {
		t.Fatalf("expected group commit to reduce SQLite write txns (< %d), got %d", unitCount, txnsUsed)
	}
	if snap.Counters["sqlite.progress_batch.items"] < unitCount {
		t.Fatalf("expected sqlite.progress_batch.items >= %d, got %d", unitCount, snap.Counters["sqlite.progress_batch.items"])
	}
	if snap.Counters["sqlite.progress_batch.flushes"] == 0 || snap.Counters["sqlite.progress_batch.flushes"] >= unitCount {
		t.Fatalf("unexpected flushes count: %d", snap.Counters["sqlite.progress_batch.flushes"])
	}
}

func TestProgressBatcherPreservesPerUnitLeaseFencing(t *testing.T) {
	t.Parallel()
	store, _ := openTestImageJobsStore(t)
	ctx := context.Background()

	unitIDs, tokens := setupRunningUnits(t, store, 3)

	type outcome struct {
		idx int
		rec *UnitLeaseState
		err error
	}
	ch := make(chan outcome, 3)
	for i := 0; i < 3; i++ {
		go func(idx int) {
			tok := tokens[idx]
			if idx == 1 {
				tok = "wrong-stale-token"
			}
			rec, err := store.UpdateImageJobUnitProgressBatched(ctx, unitIDs[idx], tok, "rendering", fmt.Sprintf("msg-%d", idx), nil)
			ch <- outcome{idx: idx, rec: rec, err: err}
		}(i)
	}
	for i := 0; i < 3; i++ {
		out := <-ch
		if out.err != nil {
			t.Fatalf("unit %d unexpected error: %v", out.idx, out.err)
		}
		if out.idx == 1 {
			if out.rec != nil {
				t.Fatalf("expected stale unit 1 to return nil, got %+v", out.rec)
			}
		} else if out.rec == nil || out.rec.Stage == nil || *out.rec.Stage != "rendering" {
			t.Fatalf("expected valid unit %d to succeed, got %+v", out.idx, out.rec)
		}
	}
}

func TestProgressBatcherRollbackSwitch(t *testing.T) {
	t.Parallel()
	store, database := openTestImageJobsStore(t)
	ctx := context.Background()

	// Toggle GO_PROGRESS_GROUP_COMMIT=false via a swapped config snapshot.
	off := database.Config().Clone()
	off.GoProgressGroupCommit = false
	dir := filepath.Dir(database.DatabaseFile())
	offStore := config.NewStore(off)
	m := observability.NewMetricsStore(100)
	offDB, err := db.Open(offStore, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = offDB.Close() }()
	_ = dir

	offImageStore := NewStore(offDB, m)
	unitIDs, tokens := setupRunningUnits(t, store, 4)

	beforeTxns := m.Snapshot().Counters["sqlite.write_txn"]
	for i := 0; i < 4; i++ {
		rec, err := offImageStore.UpdateImageJobUnitProgressBatched(ctx, unitIDs[i], tokens[i], "direct", "msg", nil)
		if err != nil || rec == nil {
			t.Fatalf("direct progress update %d failed: rec=%v err=%v", i, rec, err)
		}
	}
	snap := m.Snapshot()
	if got := snap.Counters["sqlite.write_txn"] - beforeTxns; got != 4 {
		t.Fatalf("expected 4 individual write txns when GO_PROGRESS_GROUP_COMMIT=false, got %d", got)
	}
	if snap.Counters["sqlite.progress_batch.flushes"] != 0 {
		t.Fatalf("expected 0 batch flushes when disabled, got %d", snap.Counters["sqlite.progress_batch.flushes"])
	}
}

func BenchmarkUpdateImageJobUnitProgress_SingleVsGroupCommit(b *testing.B) {
	ctx := context.Background()

	for _, conc := range []int{1, 4, 8, 16} {
		b.Run(fmt.Sprintf("Single/conc=%d", conc), func(b *testing.B) {
			store, _, metrics := openBenchImageJobsStore(b)
			unitIDs, tokens := setupRunningUnits(b, store, conc)
			beforeTxns := metrics.Snapshot().Counters["sqlite.write_txn"]

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var wg sync.WaitGroup
				for j := 0; j < conc; j++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						if _, err := store.UpdateImageJobUnitProgress(ctx, unitIDs[idx], tokens[idx], "generating", "step", nil); err != nil {
							b.Error(err)
						}
					}(j)
				}
				wg.Wait()
			}
			b.StopTimer()
			txns := metrics.Snapshot().Counters["sqlite.write_txn"] - beforeTxns
			b.ReportMetric(float64(txns)/float64(max(1, b.N)), "txns/op")
		})

		b.Run(fmt.Sprintf("GroupCommit/conc=%d", conc), func(b *testing.B) {
			store, _, metrics := openBenchImageJobsStore(b)
			unitIDs, tokens := setupRunningUnits(b, store, conc)
			beforeTxns := metrics.Snapshot().Counters["sqlite.write_txn"]

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var wg sync.WaitGroup
				for j := 0; j < conc; j++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						if _, err := store.UpdateImageJobUnitProgressBatched(ctx, unitIDs[idx], tokens[idx], "generating", "step", nil); err != nil {
							b.Error(err)
						}
					}(j)
				}
				wg.Wait()
			}
			b.StopTimer()
			txns := metrics.Snapshot().Counters["sqlite.write_txn"] - beforeTxns
			b.ReportMetric(float64(txns)/float64(max(1, b.N)), "txns/op")
		})
	}
}
