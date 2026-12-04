# L8 HTTP and SSE load tests

Run against a disposable instance with the current backend and a temporary gallery. Install the Python tools from `backend/requirements-contract.txt`. Set `BASE_URL` and, for an authenticated instance, `ACCESS_KEY` in the environment before running the probes.

Seed 12 deterministic images through the archive-import API, then run the k6 pagination, search, and binary-download scenarios.

```bash
SAMPLE_IMAGE=$(python backend-go/perf/k6/probe.py seed)
SAMPLE_IMAGE="$SAMPLE_IMAGE" k6 run backend-go/perf/k6/load_test.js
```

For app-managed gallery data, set `SAMPLE_IMAGE` to an existing filename and optionally set `GALLERY_PROMPT` to a suitable search term. Enable generation load with `ENABLE_GENERATE_SCENARIO=true` on an instance configured with a fake upstream, and use `SCENARIOS=generate` to run that scenario on its own instead of alongside the gallery and download scenarios:

```bash
SAMPLE_IMAGE="$SAMPLE_IMAGE" SCENARIOS=generate ENABLE_GENERATE_SCENARIO=true \
  GENERATE_VUS=4 k6 run backend-go/perf/k6/load_test.js
```

`SCENARIOS` accepts a comma list of `gallery`, `download`, and `generate`; leaving it unset keeps the historical behavior of running every enabled scenario.

Run the two streaming profiles separately. The stability profile keeps eight connections open through two keep-alive frames. The quota profile holds ten connections from one IP, verifies that the next gets 429, then checks that a replacement can connect after release.

```bash
python backend-go/perf/k6/probe.py sse-stability
python backend-go/perf/k6/probe.py sse-quota
```

Use `--connections` to match a target configured with different SSE limits. Run the quota profile on its own so other streams from the same client IP do not occupy its slots.

To locate a backend's throughput knee, run the arrival-rate staircase. `EXECUTOR=arrival` replaces the constant-VU scenarios with two `ramping-arrival-rate` executors that step the gallery rate 10 → 400 iterations/s (roughly 30 → 1,200 requests/s) and the download rate 2 → 67 iterations/s over 100 s. `THINK_TIME=0` removes the per-iteration pause so pacing comes from the executor instead of the VU.

```bash
SAMPLE_IMAGE=$(python backend-go/perf/k6/probe.py seed)
SAMPLE_IMAGE="$SAMPLE_IMAGE" EXECUTOR=arrival THINK_TIME=0 \
  k6 run --out json=/tmp/arrival.json backend-go/perf/k6/load_test.js
```

Override the staircase with `ARRIVAL_STAGES` and `ARRIVAL_DOWNLOAD_STAGES` (comma-separated `target:duration` pairs) and the VU ceiling with `ARRIVAL_MAX_VUS` and `ARRIVAL_DOWNLOAD_MAX_VUS`. The profile ships without thresholds because it deliberately drives each target past its knee: read latency per rate step from the JSON samples and check `dropped_iterations` for client-side VU starvation before trusting a plateau.

Latest measured Go-versus-Python results are recorded in [../RESULTS.md](../RESULTS.md).
