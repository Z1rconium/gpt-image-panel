# bench/

Reproducible frontend / backend performance comparison across git refs.

The suite measures the *same* build and benchmark set on every ref, on one
machine, in interleaved rounds, then renders the results as Markdown tables.
Interleaving matters: on a small or shared host, running all of ref A and then
all of ref B reports machine drift as a version regression (a first pass of
these numbers attributed 15% to the PGO workload that way; the interleaved
medians put it inside run-to-run noise).

## Quick start

```bash
bench/run-bench.sh                                  # latest tag vs HEAD, everything
bench/run-bench.sh --only backend --refs v3.0.1 v3.0.2 HEAD
bench/run-bench.sh --only frontend --repeats 5
bench/run-bench.sh --only http --requests 500 --concurrency 4
```

Results land in `bench/.out/` (`report.md` plus the raw logs) and the report is
printed at the end. Nothing under `bench/.out/` is tracked by git.

| Flag | Default | Meaning |
|---|---|---|
| `--refs` | `<latest tag> HEAD` | Space-separated refs; each is built in its own detached worktree |
| `--only` | `all` | `backend` (Go microbenchmarks), `http` (end-to-end HTTP), `frontend`, or `all` |
| `--rounds` | `3` | Interleaved rounds; order rotates each round |
| `--concurrency` | `2` | Load-generator concurrency for `--only http` |
| `--requests` | `300` | Requests per path for `--only http` |
| `--repeats` | `5` | Playwright navigation repeats per viewport for `--only frontend` |
| `--out` | `bench/.out` | Output directory |
| `--keep-worktrees` | off | Leave `bench/.worktrees/` behind for inspection |

## Requirements

- Go 1.24 with CGO and libvips headers (`libvips-dev`, `pkg-config`) — the
  backend benchmarks build the real imaging path.
- Node 22+ (the HTTP seeding step uses `node:sqlite`).
- Playwright Chromium: `npm --prefix frontend run test:e2e:install`.
- A quiet machine. Close other work: contention shows up directly in p95.

## What is measured

**Backend microbenchmarks** (`--only backend`) — the benchmarks that exist in
every compared ref, run from prebuilt test binaries so compilation cannot leak
into the numbers:

| Benchmark | Path it covers |
|---|---|
| `BenchmarkGatewayOverhead` | middleware + routing + JSON + gzip for a gallery list |
| `BenchmarkPGOWorkload` | mixed gateway workload (list, FTS search, preview, SSE, paste-back) |
| `BenchmarkUpdateImageJobUnitProgress_*` | per-unit job progress writes (`Single` vs `GroupCommit`) |
| `BenchmarkClientPoolGetAlternating*` | shared HTTP transport pool lookup |
| `BenchmarkThumbnailLibvips2048PNG*` | libvips 2048² PNG thumbnail (`spikes/libvips` reference path) |
| `TestGalleryQueryBenchmarks` | gallery page/cursor/FTS p50/p95 against 10k and 100k rows |

Benchmarks added after the oldest compared ref are skipped automatically, so a
ref is never reported as `n/a` for a benchmark that simply did not exist yet
only if it exists in all refs; otherwise the row is dropped.

**End-to-end HTTP** (`--only http`) — builds each ref's `gpt-image-panel`
server binary, seeds an identical 5000-row SQLite gallery, starts one server
per ref and drives keep-alive requests against `/health`, `/api/version` and
two `/api/gallery` pages, reporting p50/p95/p99. The generator is
`loadgen/main.go`, a dependency-free Go client. Server and generator share the
machine, so read these as relative numbers under a fixed concurrency, not as
capacity limits.

**Frontend** (`--only frontend`) — builds each ref's production bundle and
reports two layers:

- delivery: `frontend/scripts/bundle-budget.mjs` (homepage JS and main CSS
  gzip, OGL chunk), total JS/CSS gzip and initial chunk count from `build/`;
- runtime: the repo's own `frontend/tests/perf/home.spec.ts` under
  `playwright.perf.config.mjs`, repeated per viewport, reporting LCP, CLS,
  load duration and script transfer bytes (medians, with a p10–p90 spread).

Runtime numbers come from `vite preview` with API calls mocked in the browser,
so they are comparable across refs but not comparable to a CDN deployment
(no brotli, no latency, no cache).

## Files

| File | Role |
|---|---|
| `run-bench.sh` | Orchestrator: resolves refs, creates worktrees, runs stages, renders `report.md` |
| `backend-micro.sh` | Go benchmarks, interleaved rounds |
| `backend-http.sh` | Server binaries + seeding + `loadgen`, interleaved rounds |
| `frontend-perf.sh` | Bundle build, budget report, Playwright vitals |
| `aggregate.mjs` | Raw output → Markdown tables |
| `loadgen/` | Small keep-alive HTTP load generator (own Go module, no deps) |
| `seed-gallery.cjs` | Deterministic gallery rows for the HTTP stage |
| `playwright.perf.config.mjs` | Playwright config that serves a given ref's build |
| `lib.sh` | Logging, label sanitising, worktree helpers |

## Reading the result

`report.md` has one table per layer and a Δ column against the first ref. Use
it as:

- a **regression tripwire** — a delta outside the observed spread needs an
  explanation before the ref ships;
- a **before/after record** for a performance batch, pasted into the changelog;

not as a gate. The absolute numbers belong to the machine that produced them.
