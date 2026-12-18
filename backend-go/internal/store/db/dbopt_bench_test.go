package db_test

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/storetest"
)

// dboptWriteConcurrency lists the writer concurrency levels for plan item 06.
var dboptWriteConcurrency = []int{1, 4, 16}

// BenchmarkDboptWriteTx measures serialized write-transaction throughput at
// concurrency 1/4/16 (plan item 06). Each operation is one BEGIN IMMEDIATE
// transaction inserting a gallery row (fires the FTS trigger and version
// bump), the heaviest common write shape. Reports ns/op so higher concurrency
// contention shows up as a per-op regression.
func BenchmarkDboptWriteTx(b *testing.B) {
	ctx := context.Background()
	for _, rows := range []int{20000} {
		for _, conc := range dboptWriteConcurrency {
			b.Run(fmt.Sprintf("rows=%d/conc=%d", rows, conc), func(b *testing.B) {
				d := storetest.OpenTempDB(b)
				if err := storetest.SeedGallery(ctx, d, storetest.GallerySpec{Rows: rows, Collections: 2, CollectionSize: 10}); err != nil {
					b.Fatalf("seed: %v", err)
				}
				var counter atomic.Int64
				counter.Store(int64(rows))
				b.ResetTimer()
				b.SetParallelism(conc)
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						n := counter.Add(1)
						id := fmt.Sprintf("bench-w-%d-%d", conc, n)
						err := d.WriteTx(ctx, func(conn *sql.Conn) error {
							_, err := conn.ExecContext(ctx, `
								INSERT INTO gallery_entries (id, prompt, size, filename, created_at, favorite, sort_seq)
								VALUES (?, 'bench write', '1024x1024', ?, '2026-05-18T12:00:00+00:00', 0, ?)`,
									id, id+".png", n)
							return err
						}, db.WithMetricName("bench_write"))
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			})
		}
	}
}

// BenchmarkDboptWriteCommitLatency measures the commit-phase latency
// distribution of a burst of write transactions (plan items 06 and 08). It
// reports p50/p95/p99 of the full WriteTx round trip so WAL checkpoint stalls
// (item 08) surface as tail latency rather than average throughput.
func BenchmarkDboptWriteCommitLatency(b *testing.B) {
	ctx := context.Background()
	for _, conc := range dboptWriteConcurrency {
		b.Run(fmt.Sprintf("conc=%d", conc), func(b *testing.B) {
			d := storetest.OpenTempDB(b)
			if err := storetest.SeedGallery(ctx, d, storetest.GallerySpec{Rows: 20000, Collections: 2, CollectionSize: 10}); err != nil {
				b.Fatalf("seed: %v", err)
			}
			const total = 2000
			lat := make([]float64, 0, total)
			var mu sync.Mutex
			var counter atomic.Int64
			counter.Store(20000)
			b.ResetTimer()
			var wg sync.WaitGroup
			sem := make(chan struct{}, conc)
			for i := 0; i < total; i++ {
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					n := counter.Add(1)
					id := fmt.Sprintf("bench-c-%d-%d", conc, n)
					start := time.Now()
					err := d.WriteTx(ctx, func(conn *sql.Conn) error {
						_, err := conn.ExecContext(ctx, `
							INSERT INTO gallery_entries (id, prompt, size, filename, created_at, favorite, sort_seq)
							VALUES (?, 'bench commit', '1024x1024', ?, '2026-05-18T12:00:00+00:00', 0, ?)`,
								id, id+".png", n)
						return err
					}, db.WithMetricName("bench_commit"))
					if err != nil {
						b.Error(err)
						return
					}
					ms := float64(time.Since(start).Nanoseconds()) / 1e6
					mu.Lock()
					lat = append(lat, ms)
					mu.Unlock()
				}()
			}
			wg.Wait()
			b.StopTimer()
			p50, p95, p99 := percentile(lat, 0.50), percentile(lat, 0.95), percentile(lat, 0.99)
			b.ReportMetric(p50, "p50-ms")
			b.ReportMetric(p95, "p95-ms")
			b.ReportMetric(p99, "p99-ms")
			b.ReportMetric(float64(len(lat)), "samples")
		})
	}
}

func percentile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	// insertion sort is fine for a few thousand samples and keeps this
	// dependency-free; copy so callers can reuse the slice.
	out := make([]float64, len(sorted))
	copy(out, sorted)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	idx := int(q * float64(len(out)-1))
	return out[idx]
}
