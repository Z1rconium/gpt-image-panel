package imagejobs

import (
	"context"
	"fmt"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/storetest"
)

// BenchmarkDboptGetGenerateSSEEdges covers plan item 07: the SSE poll edge
// read. It measures the list edge (queued/running count + max updated_at) and
// the per-job edge batch separately, across "few active + large history" and
// "burst queue" job-table shapes.
func BenchmarkDboptGetGenerateSSEEdges(b *testing.B) {
	ctx := context.Background()
	shapes := []struct {
		name            string
		active, history int
	}{
		{"few-active-large-history", 5, 20000},
		{"burst-queue", 2000, 5000},
	}
	for _, shape := range shapes {
		b.Run(shape.name, func(b *testing.B) {
			d := storetest.OpenTempDB(b)
			if err := storetest.SeedGenerateJobs(ctx, d, shape.active, shape.history, storetest.DefaultSeed); err != nil {
				b.Fatalf("seed jobs: %v", err)
			}
			s := NewStore(d, observability.NewMetricsStore(100))
			activeStatuses := []string{"queued", "running"}
			// Per-job edges for the active set (same-task multi-subscriber
			// collapses to these IDs server-side).
			jobIDs := make([]string, 0, shape.active)
			for i := 0; i < shape.active && i < 500; i++ {
				jobIDs = append(jobIDs, fmt.Sprintf("job-%08d", i))
			}

			b.Run("list-edge", func(b *testing.B) {
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, _, _, err := s.GetGenerateSSEEdges(ctx, activeStatuses, nil, true); err != nil {
						b.Fatal(err)
					}
				}
			})
			if len(jobIDs) > 0 {
				b.Run("job-edges", func(b *testing.B) {
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if _, _, _, err := s.GetGenerateSSEEdges(ctx, nil, jobIDs, false); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
