# L8 k6 Load Test Suite

Covers the four load scenarios defined in `plan/go-backend-migration-plan.zh-CN.md` (§5 L8):

1. `gallery_pagination`: `/api/gallery` page/cursor queries + `/api/gallery/search` FTS POST queries
2. `file_download`: `/api/image/{filename}` binary file download (or `/health` fallback when gallery is empty)
3. `sse_connections`: long-lived `/api/generate/jobs/events` SSE subscriptions
4. `concurrent_generate` (opt-in via `ENABLE_GENERATE_SCENARIO=true`): concurrent `/api/generate` submissions against a local fake upstream

## Usage

```bash
BASE_URL=http://127.0.0.1:9090 ACCESS_KEY=your-key k6 run backend-go/perf/k6/load_test.js
```

Enable concurrent generation against a fake upstream:

```bash
BASE_URL=http://127.0.0.1:9090 ACCESS_KEY=your-key ENABLE_GENERATE_SCENARIO=true k6 run backend-go/perf/k6/load_test.js
```
