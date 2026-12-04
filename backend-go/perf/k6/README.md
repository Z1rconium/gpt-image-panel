# L8 HTTP and SSE load tests

Run against a disposable instance with the current backend and a temporary gallery. Install the Python tools from `backend/requirements-contract.txt`. Set `BASE_URL` and, for an authenticated instance, `ACCESS_KEY` in the environment before running the probes.

Seed 12 deterministic images through the archive-import API, then run the k6 pagination, search, and binary-download scenarios.

```bash
SAMPLE_IMAGE=$(python backend-go/perf/k6/probe.py seed)
SAMPLE_IMAGE="$SAMPLE_IMAGE" k6 run backend-go/perf/k6/load_test.js
```

For app-managed gallery data, set `SAMPLE_IMAGE` to an existing filename and optionally set `GALLERY_PROMPT` to a suitable search term. Enable generation load with `ENABLE_GENERATE_SCENARIO=true` on an instance configured with a fake upstream.

Run the two streaming profiles separately. The stability profile keeps eight connections open through two keep-alive frames. The quota profile holds ten connections from one IP, verifies that the next gets 429, then checks that a replacement can connect after release.

```bash
python backend-go/perf/k6/probe.py sse-stability
python backend-go/perf/k6/probe.py sse-quota
```

Use `--connections` to match a target configured with different SSE limits. Run the quota profile on its own so other streams from the same client IP do not occupy its slots.

Latest measured Go-versus-Python results are recorded in [../RESULTS.md](../RESULTS.md).
