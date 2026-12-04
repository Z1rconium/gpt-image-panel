# L8 performance results: Go backend vs Python v2.0.1

Measured 2026-12-03 on the development host, using the L8 harness in
`internal/api/gateway/perf_l8_test.go` and the shared-corpus Python probe in
`perf/compare-python-images.py`.

## Environment

| Item | Value |
| --- | --- |
| Host | Linux, 2 logical CPUs, 5.9 GiB RAM |
| CPU affinity | `taskset -c 0`, `GOMAXPROCS=1` (single-core comparison) |
| Go | 1.24.4, `libvips` 8.16.1 |
| Python | 3.13.5, Pillow 13.0.0, FastAPI 0.165.0, Granian |
| Go tree | `52849c1` (v3.0.0 line) |
| Python baseline | v2.0.1 commit `b0feafd`, fresh venv from its `requirements.txt` |
| Input corpus | The 2048x2048 RGBA PNGs written by the Go benchmark (`L8_CORPUS_OUT`) |

Both implementations process byte-identical `thumbnail.png`, `primary.png`,
`result.png`, and `mask.png`; the Go thumbnail uses WebP Q82/effort 4 through
libvips and the Python thumbnail uses Pillow LANCZOS + WebP Q82/method 4.

## Reproduction

```bash
corpus_dir=$(mktemp -d)
taskset -c 0 env GOMAXPROCS=1 RUN_GO_BENCHMARKS=true L8_CORPUS_OUT="$corpus_dir" \
  go -C backend-go test -tags sqlite_fts5 -v \
  -run '^TestL8PerformanceComparison$' -count=1 ./internal/api/gateway

taskset -c 0 python backend-go/perf/compare-python-images.py "$V2_SOURCE" "$corpus_dir"
```

The Python startup/idle-RSS figures were captured with the same data directories,
`ALLOW_UNAUTHENTICATED=true`, and `/health` readiness polling used by the Go
harness. The whole Granian process tree was summed for RSS.

## Primary comparison (same host, same corpus)

Medians of consecutive runs (five iterations per image benchmark and per startup
batch); Python v2.0.1 was measured on this host rather than taken from the
historical constants in the test.

| Metric | Go | Python v2.0.1 | Result |
| --- | ---: | ---: | --- |
| Cold start to `/health` (p50) | **40.05 ms** | 446.85 ms | Go 11.2x faster |
| Idle RSS | **39.04 MB** | 125.89 MB | Go 3.2x lower |
| 2048x2048 thumbnail, 1 core | 9.41 img/s (p50 105.0 ms) | **13.17 img/s** (p50 75.9 ms) | Python 1.40x faster |
| 2048x2048 masked paste-back (p50) | **222.94 ms** | 315.58 ms | Go 1.42x faster |
| 2048x2048 masked paste-back (p95) | **226.35 ms** | 320.82 ms | Go 1.42x faster |

Go-only in-process SSE fan-out (20 events per subscriber, medians):

| Subscribers | p50 | p95 |
| ---: | ---: | ---: |
| 100 | 0.002 ms | 0.004 ms |
| 1,000 | 0.026 ms | 0.031 ms |

Go thumbnail scaling with the full host allocation
(`taskset -c 0,1 GOMAXPROCS=2`): **16.05 img/s** with two workers, 1.7x the
single-core rate.

## Comparison with the historical constants in the test

`perf_l8_test.go` still carries the original Python baseline values. They are
useful as a historical reference, but they were not reproducible on this host:
the same v2.0.1 source with current Pillow was about 2.5x faster at thumbnails
and 4.8x faster at paste-back than those constants.

| Metric | Go | Historical Python baseline | Result |
| --- | ---: | ---: | --- |
| Cold start (p50) | **40.05 ms** | 1281.76 ms | Go 32.0x faster |
| Idle RSS | **39.04 MB** | 117.93 MB | Go 3.0x lower |
| 2048x2048 thumbnail, 1 core | **9.41 img/s** | 5.32 img/s | Go 1.77x faster |
| Masked paste-back (p50) | **222.94 ms** | 1524.06 ms | Go 6.84x faster |
| Masked paste-back (p95) | **226.35 ms** | 1634.71 ms | Go 7.22x faster |

## k6 end-to-end HTTP and SSE load test

Tooling: k6 v2.4.0, script `perf/k6/load_test.js`, 30 seconds per profile.
Both servers were started with `ALLOW_UNAUTHENTICATED=true` and seeded with the
same 12 deterministic images through `perf/k6/probe.py seed`.

The script's setup step validates `SAMPLE_IMAGE` with `GET` instead of `HEAD`
because the Python v2.0.1 baseline returns 405 for media `HEAD` requests. The
measured scenarios themselves are unchanged.

### Normal load: 10 gallery VUs + 5 download VUs

| Metric | Go | Python v2.0.1 | Result |
| --- | ---: | ---: | --- |
| HTTP request rate | **171.11 req/s** | 165.32 req/s | sleep-bound; Go +3.5% |
| `http_req_duration` p95 | **2.94 ms** | 9.60 ms | Go 3.3x lower |
| Gallery search p95 | **3.69 ms** | 11.68 ms | Go 3.2x lower |
| Image download p95 | **2.82 ms** | 7.90 ms | Go 2.8x lower |
| Failed requests | 0.00% | 0.00% | both pass |
| Checks | 100% | 100% | both pass |

### High load: 50 gallery VUs + 20 download VUs

| Metric | Go | Python v2.0.1 | Result |
| --- | ---: | ---: | --- |
| HTTP request rate | **824.72 req/s** | 444.69 req/s | Go 1.85x higher |
| `http_req_duration` p95 | **4.08 ms** | 99.92 ms | Go 24.5x lower |
| Gallery search p95 | **4.96 ms** | 111.23 ms | Go 22.4x lower |
| Image download p95 | **3.13 ms** | 21.80 ms | Go 7.0x lower |
| Iteration duration p95 | **210.07 ms** | 468.68 ms | Go 2.2x lower |
| Failed requests | 0.00% | 0.00% | both pass |
| Checks | 100% | 100% | both pass |

The normal profile is limited by the script's fixed 0.2 s think time per
iteration, not by either backend. At the high profile the Python backend starts
to queue (iteration p95 469 ms versus the 200 ms think-time floor), while Go
stays near the floor at about 825 requests/s.

### SSE profiles

| Profile | Go | Python v2.0.1 |
| --- | --- | --- |
| Stability: 8 streams, two keep-alives each | pass; slowest initial event 17.4 ms | pass; slowest initial event 28.7 ms |
| Quota: 10 connections, then an 11th | 11th gets **429**; replacement connects after release | probe observed **200** for the 11th connection |

The Go quota profile passes as written. The Python v2.0.1 run did not reproduce
the Go-style pre-stream 429 in this harness: the 11th connection was accepted at
the HTTP layer. Treat the Python quota result as inconclusive rather than a
clean pass or fail; it needs a backend-specific probe that tracks connection
lifetime.

The generation scenario was not run because it requires an instance wired to a
fake upstream.

## Notes

- Startup and memory are the clearest Go wins: the standalone binary reaches
  `/health` in about 40 ms and settles near 39 MB RSS.
- Paste-back is about 1.4x faster than the same-host Python implementation and
  more than 6x faster than the frozen historical baseline.
- Single-core 2K thumbnail throughput is the one regression against same-host
  Pillow: Go/libvips is about 29% slower on this RGBA PNG workload. The gap is
  worth profiling in the libvips thumbnail/alpha/WebP path before claiming a
  universal thumbnail win.
- The Python v2.0.1 startup result varied with page-cache state: 446.85 ms warm
  median, 634.51 ms on the first cold run. The historical 1281.76 ms constant is
  not reproducible here.
- SSE fan-out is in-process and has no equivalent in the Python harness; it is
  reported for Go capacity planning only.
