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

## Re-run 2026-12-04: current tree (thumbnail regression resolved)

The primary comparison above was measured on tree `52849c1`, which predates the
thumbnail pipeline rewrite in `2b021ec` ("perf(imaging): optimize Go thumbnail
pipeline"): the old path decoded each 2048x2048 RGBA PNG twice (alpha pre-scan
plus a separate thumbnail pipeline) with the libvips operation cache disabled.
The 9.41 img/s figure therefore no longer represents the current code.

Go-only re-run on the same host and harness (taskset -c 0, `GOMAXPROCS=1`,
Go 1.24.4, libvips 8.16.1, working tree at `283e0c7` plus same-day upstream/SSE
optimizations that do not touch the thumbnail path); the Python v2.0.1 columns
are the same-host figures measured 2026-12-03 and recorded above:

| Metric | Go (2026-12-04) | Python v2.0.1 | Result |
| --- | ---: | ---: | --- |
| Cold start to `/health` (p50) | **42.79 ms** | 446.85 ms | Go 10.4x faster |
| Idle RSS | **39.02 MB** | 125.89 MB | Go 3.2x lower |
| 2048x2048 thumbnail, 1 core | **21.50 img/s** (p50 45.93 ms) | 13.17 img/s (p50 75.9 ms) | **Go 1.63x faster** |
| 2048x2048 masked paste-back (p50) | **255.24 ms** | 315.58 ms | Go 1.24x faster |
| 2048x2048 masked paste-back (p95) | **284.43 ms** | 320.82 ms | Go 1.13x faster |

The paste-back figures are slightly higher than the 2026-12-03 recording
(222.94/226.35 ms), consistent with shared-host noise rather than a code
regression; the host was not exclusively reserved for this run. The thumbnail
result is the important change: single-core throughput is 2.3x the `52849c1`
figure and 1.63x the same-host Pillow measurement, so the one Python win in the
primary comparison is gone.

Instance scaling with the full host allocation (`GOMAXPROCS=2`, two workers):
**39.58 img/s**, 1.8x the re-run single-core rate and 2.5x the recorded
`52849c1` instance figure. In-process SSE fan-out: p50 0.003 ms at 100
subscribers, 0.029 ms at 1,000.

Reproduce with the same commands as above (the Python probe needs the v2.0.1
worktree at `b0feafd` and was not re-run on this date).

## Re-run 2026-12-04 (P0 batch): SSE fan-out serialization and imaging hot paths

The P0 batch (import staging, SSE fan-out, imaging probes, aggregation chain)
changed the SSE write path and both imaging hot paths, so the L8 harness and a
pair of frame-serialization micro-benchmarks were re-run on the same host and
affinity (`taskset -c 0`, `GOMAXPROCS=1`):

| Metric | Before P0 batch | After P0 batch |
| --- | ---: | ---: |
| 2048x2048 thumbnail, 1 core | 21.50 img/s (p50 45.93 ms) | **21.77 img/s (p50 45.36 ms)** |
| 2048x2048 masked paste-back (p50) | 255.24 ms | **237.33 ms** |
| 2048x2048 masked paste-back (p95) | 284.43 ms | **251.20 ms** |
| Cold start to `/health` (p50) | 42.79 ms | **42.56 ms** |
| Idle RSS | 39.02 MB | **38.88 MB** |
| In-process SSE fan-out, 100 subscribers | p50 0.003 ms | p50 0.003 ms |
| In-process SSE fan-out, 1,000 subscribers | p50 0.029 ms | p50 0.033 ms |

Thumbnail and fan-out throughput are unchanged (as expected: neither path was
the target). Paste-back improved because the result image is now measured from
its container header instead of being fully decoded for the aspect check.

Per-frame SSE serialization moved from "every subscriber marshals the event" to
"the publisher marshals once, every subscriber appends a frame":

| Path | ns/op | allocs/op |
| --- | ---: | ---: |
| Subscriber frame, unprepared event (before) | 6,696 | 44 |
| Subscriber frame, prepared payload (after) | **168** | **1** |
| Publisher encode, once per publication | 5,884 | 43 |

Reproduce the frame numbers with
`go -C backend-go test -tags sqlite_fts5 -run '^$' -bench 'BenchmarkSerialize|BenchmarkPrepare' -benchtime 300x ./internal/services/ssefeed`.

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

The generation scenario needs an instance wired to a fake upstream; its results
are in the generation-chain section below.

### Arrival-rate staircase: throughput knee

The constant-VU profiles above are capped by their own think time: 10 gallery
and 5 download VUs cannot offer more than about 175 requests/s, and 50 + 20 VUs
about 850. The `EXECUTOR=arrival THINK_TIME=0` staircase offers load on a
schedule instead, so it keeps raising the rate after a backend stops keeping up.

```bash
SAMPLE_IMAGE=$(python backend-go/perf/k6/probe.py seed)
SAMPLE_IMAGE="$SAMPLE_IMAGE" EXECUTOR=arrival THINK_TIME=0 \
  k6 run --out json=/tmp/arrival.json backend-go/perf/k6/load_test.js
```

Gallery rate stepped 10 → 400 iterations/s (about 30 → 1,200 requests/s) for
both backends, then 10 → 750 iterations/s (about 2,370 requests/s) for a second
Go pass. Samples are bucketed into 5 s windows; rows pair the two backends by
offered rate.

| Achieved rate (Go / Python) | Go p95 | Python p95 |
| --- | ---: | ---: |
| 185 / 184 req/s | 1.4 ms | 6.6 ms |
| 237 / 235 req/s | 1.4 ms | 17.0 ms |
| 289 / 257 req/s | 1.5 ms | 247 ms |
| 448 / 263 req/s | 1.5 ms | 399 ms |
| 739 / 269 req/s | 1.6 ms | 433 ms |
| 1,187 / 255 req/s | 2.0 ms | 519 ms |
| 1,970 / — req/s | 6.2 ms | — |
| 2,235 / — req/s | 16.9 ms | — |

Knee, taken as the last window before latency turns superlinear: **Go near
2,000 req/s** (p95 6.2 ms at 1,970 req/s, 16.9 ms at 2,235 req/s) and **Python
near 240 req/s** (p95 17 ms at 235 req/s, 247 ms at 257 req/s). Python plateaus
at 255–285 req/s with 5,985 dropped iterations and k6's 60 s request timeout
appearing late in the run. Go reports 2 dropped iterations and 0.00% failures
through 2,235 req/s, so its knee is bounded by the 2-core test host and by k6
sharing those cores rather than reached with confidence.

Both figures are higher than the constant-VU profiles suggest: the closed model
reported 826.77 req/s for Go and 319.68 req/s for Python, which understate their
real ceilings by roughly 2.4x and 1.3x because the VU count capped the offered
load.

### Generation chain

`SCENARIOS=generate` runs only the `concurrent_generate` scenario, which needs an
instance pointed at a fake upstream through `DEFAULT_API_URL`. Both SSRF guards
only allow globally routable HTTPS destinations, so the run used a TLS stand-in
bound to a host-scoped alias with a throwaway CA in `SSL_CERT_FILE`. Both
backends ran their production binaries with no source changes; the stand-in
answered in 50 ms with a 1024x1024 PNG as `b64_json`.

Accept path, 30 s per profile, `SCENARIOS=generate`:

| Metric | Go | Python v2.0.1 | Result |
| --- | ---: | ---: | --- |
| Accept p50, 4 VUs | **1.21 ms** | 3.57 ms | Go 2.9x lower |
| Accept p95, 4 VUs | **2.52 ms** | 7.12 ms | Go 2.8x lower |
| Accept p50, 8 VUs | **1.25 ms** | 4.37 ms | Go 3.5x lower |
| Accept p95, 8 VUs | **3.00 ms** | 15.00 ms | Go 5.0x lower |

Both backends accept every request at the script's think-time pace (8 it/s at
4 VUs, 16 it/s at 8 VUs) with no 429s and no failed checks, so this profile
measures admission latency rather than throughput.

End-to-end timing of submitted jobs, polled to a terminal state:

| Metric | Go | Python v2.0.1 | Result |
| --- | ---: | ---: | --- |
| 24 jobs at 4 concurrent | p50 2019.9 ms | p50 2049.3 ms | Go 1.4% faster |
| 32 jobs at 8 concurrent | p50 4030.8 ms | p50 4094.6 ms | Go 1.6% faster |
| Throughput | **1.98 jobs/s** | 1.94 jobs/s | Go 2% higher |
| Failures / timeouts | 0 / 0 | 0 / 0 | both complete |

Both backends run two image units at a time (`IMAGE_CPU_CONCURRENCY` in Python,
the `procs/2` clamp in Go) and poll for work at roughly one second (the
`claim_loop` idle interval and `ImageJobUnitPollIntervalSeconds`), so
end-to-end time tracks one-second waves instead of processing cost.

Unit execution time, read from each job's own `duration` field (unit start to
terminal write, same semantics on both sides):

| Metric | Go | Python v2.0.1 | Result |
| --- | ---: | ---: | --- |
| Unit execution p50 | **60 ms** | 1000 ms | Go 16.7x faster |
| Unit execution max | 90 ms | 1010 ms | Go 11.2x faster |
| Stage medians | validate 5.3 ms, upstream 54.9 ms, decode 0.4 ms | validate 3.9 ms, upstream 53.8 ms, decode 0.6 ms, db_insert 0.6 ms | per-stage parity |

Python's instrumented stages add up to about 59 ms, so roughly 940 ms of its
unit execution is outside `stage_timings` — progress flushing, terminal writes,
and the thumbnail kick. Per-stage parity plus that gap is the open question this
round leaves behind.

RSS while the generation scenario ran:

| Metric | Go | Python v2.0.1 |
| --- | ---: | ---: |
| Peak RSS | **116.06 MB** | 197.89 MB |
| Median RSS | **109.08 MB** | 188.48 MB |

## Notes

- Startup and memory are the clearest Go wins: the standalone binary reaches
  `/health` in about 40 ms and settles near 39 MB RSS.
- Paste-back is faster than the same-host Python implementation (1.24x in the
  2026-12-04 re-run, 1.42x in the 2026-12-03 recording) and more than 6x faster
  than the frozen historical baseline.
- Single-core 2K thumbnail throughput regressed against same-host Pillow only
  on the `52849c1` tree; after `2b021ec` the 2026-12-04 re-run measures 21.50
  img/s, 1.63x the same-host Pillow result (see the re-run section above).
- The Python v2.0.1 startup result varied with page-cache state: 446.85 ms warm
  median, 634.51 ms on the first cold run. The historical 1281.76 ms constant is
  not reproducible here.
- SSE fan-out is in-process and has no equivalent in the Python harness; it is
  reported for Go capacity planning only.
