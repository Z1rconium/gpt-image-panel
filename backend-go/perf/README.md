# Go migration performance checks

The Go L8 benchmark measures readiness, idle RSS, thumbnail throughput, masked-edit paste-back, and in-process SSE fan-out. Set `L8_CPU` to an available logical CPU and `V2_SOURCE` to a worktree at the frozen v2.0.1 commit `b0feafd0869df96eb0fea295379b8966fb84f90e`. Install that worktree's locked Python dependencies for the comparison.

```bash
corpus_dir=$(mktemp -d)
taskset -c "$L8_CPU" env GOMAXPROCS=1 RUN_GO_BENCHMARKS=true L8_CORPUS_OUT="$corpus_dir" \
  go -C backend-go test -tags sqlite_fts5 -v -run '^TestL8PerformanceComparison$' -count=1 ./internal/api/gateway
taskset -c "$L8_CPU" python backend-go/perf/compare-python-images.py "$V2_SOURCE" "$corpus_dir"
```

Both implementations use the same PNG inputs, mask, CPU affinity, and thumbnail settings. For instance throughput, run a second Go measurement at the deployment's CPU allocation.

Latest single-core results are recorded in [RESULTS.md](RESULTS.md).

See the [load-test instructions](k6/README.md) for end-to-end pagination, binary downloads, SSE keep-alives, and connection quotas.
