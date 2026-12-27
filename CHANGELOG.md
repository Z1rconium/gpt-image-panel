# Changelog

## v3.1.0

- Choose the assistant, vision and Agent models from the current endpoint's `/v1/models` list in Settings. Search or refresh the list, or type a model ID manually.
- Choose an Agent model for one message and its tool calls. The next message follows the saved settings. Changing the connection clears pending selections, and oversized attachment lists keep the draft intact.
- Validate streamed tool calls, sanitize Agent replies, and improve cancellation and recovery of linked image jobs. Web search and image tools are mutually exclusive within a turn.
- Verify proxy and destination TLS identities separately. Limit memory and staging space during image edits and orientation correction.
- Add per-IP Agent limits of 60 turns per minute and USD 100 in tracked image estimates per rolling day by default. Set either limit to zero to disable it. Expired records are removed in batches.
- **Upgrade** from SQLite schema 43 to 44 on startup. Back up `./data` before upgrading so you can restore the previous database if you roll back.

## v3.0.6

- Land the SQLite database optimization plan (`plan/db-optimization-2026-12-18.md`) behind a fixed-seed, interleaved A/B benchmark harness (`internal/store/storetest` + `bench/dbopt-bench.sh`, benchstat across refs). Collection list merges the duplicate per-collection cover subquery into one `LEFT JOIN` (list `-50%`, single get `-45%`); a covering `gallery_collection_items` ordering index on `(collection_id, (position IS NULL), position, added_at, image_id)` replaces the narrower `(collection_id, position)` index so the reference-list, detail-ID and full-export queries drop their temporary sort (reference IDs `-29%`, export `-42%`, collection-item writes neutral) — shipped as an idempotent startup ensure because the shared schema version stays pinned at 43; unfiltered gallery stats split into two covering-index queries (`COUNT(*)` + total-bytes) cutting cache-miss reload `-44%`; and first deep-page jumps seed their anchor through the covering `(sort_seq, id)` index instead of scanning full rows (seed probe `-62%`). Redundant-index removal, write-transaction restructuring, SSE polling, WAL checkpoint and pool/memory tuning were measured and intentionally left unchanged (no significant win / already optimal).

## v3.0.5

- Land the backend-go optimization plan (`P1–P16` + low-priority batches): image validate/normalize keeps rasters in C memory (time `-17..-27%`, Go heap `-90%+`), chroma removal and paste-back share pooled scratch buffers with parallel strip traversal and alpha-only mask decode, `thumb_fast` batches JPEG scanlines (16 rows/call), writes WebP directly into the glib buffer and streams large PNG thumbnails; the store caches `busy_timeout` per connection generation with strict SQLite busy classification and count-cache FIFO eviction; SSE edge pollers derive from the container lifecycle and join bounded shutdown drains, agent turn streams wake subscribers through a coalesced per-turn poller instead of 400ms subscriber polls, and the gateway moves to table-driven routes with `405`+`Allow` plus per-`(repo, proxy)` version-check caching for precompressed static negotiation.
- Stream the heavy maintenance paths (`P1-3`/`P1-7`): gallery GC scans the whole directory with batched `ReadDir` so tail orphans always get a pass, and background exports feed the ZIP writer from the 500-row batch iterator instead of retaining the full row slice (100k rows previously held ~68 MiB).
- Merge gallery stats misses through singleflight and cache definitive empty searches (`P1-9`): repeated short-word misses drop from ~18ms to sub-0.1ms cache hits with byte-identical responses, and stale deep-page anchors are recycled in bounded batches on version bumps.
- Make write admission cancellable with an adaptive progress window (`P1-8`): a queued writer with a 15ms deadline returns in ~15ms instead of waiting out the whole transaction holder, idle lone writes pay ~window/8, and the group-commit cap is selectable via `GO_PROGRESS_GROUP_COMMIT_WINDOW_MS`; edit multipart uploads and AI preview reads enforce early size caps (`P1-10`) so oversized files are rejected before allocation.
- Fix the go-review `P0` batch: import publishing is insert-only (never overwrites an existing gallery file), paste-back returns its pooled buffer only after the last read, progress batching fences by `(UnitID, ClaimToken)`, and R2 sync consumer errors propagate through the errgroup.
- Harden store transactions and lifecycle failure paths: panicking write transactions roll back the recycled connection, retried busy scans reset accumulated rows, transient SSE edge errors back off instead of killing the poller, and shutdown drains are bounded.
- Reliability review (`A1–A4`): background loops restart with bounded backoff instead of dying silently, the maintenance heartbeat stops zeroing the dispatcher's `active_units`, unit success counts only after the fenced terminal write with new `gallery_save`/`unit_commit` stage metrics, runtime gauges expose live RSS/heap/goroutines, observability snapshots cache per-metric summaries between scrapes, and the vision preview cache is only flushed by preview-affecting config changes (`A1`).

## v3.0.4

- Push gallery deep-page anchor skips into SQLite (`LIMIT ? OFFSET ?` within the anchored keyset range instead of materializing up to 10,100 skipped rows in Go), cutting 50k-row 100-page jumps (`page_size=100`) from `239–263 ms` / `41.1 MB` / `649k allocs` to `3.5–13.2 ms` / `275–285 KB` / `~5.3k allocs`.
- Traverse chroma background removal with double-buffered layered `[]int32` frontiers and reuse `visited` in place as the `0/255` alpha mask for `gaussianBlurGray`, cutting 2048² full-green Go heap allocations `73%` vs `v3.0.3` (`132.8 MB` → `35.4 MB`; `-91.9%` vs `v3.0.1`'s `450.7 MB`) and `conc=4` peak RSS `1.25 GB` → `334 MB`, while deferring paste-back feather mask generation until after the keep-region drift guard passes (`skipped:keep_region_changed` allocations `71.2 MB` → `56.9 MB`).
- Consolidate all 38 `gallery_entries` scan targets into a per-query `galleryRowScanner` (deduplicating export row scanning, adding explicit `LIMIT` slice capacity hints, and reversing `prev` cursor pages in place with `slices.Reverse`), dropping `BenchmarkPGOWorkload` allocations `33%` (`4,578` → `3,080` allocs/op, `1.17 MB` → `0.74–0.80 MB`).
- Replace `io.ReadAll`'s 1.25× growth on unknown-length upstream bodies with bounded 2× doubling (`4 MiB` unknown-length reads: `20.0 ms` / `21.1 MB` / `39 allocs` → `6.0–6.8 ms` / `12.6 MB` / `18 allocs`), pool fixed 64 KiB SSE `bufio.Reader` instances (`64 B` frame: `32–42 µs` / `66.3 KB` → `4.8–5.0 µs` / `763 B`), and check `maxFrameBytes` before 2× frame growth (`4 MiB` SSE frame: `24.4 MB` → `16.7 MB`).
- Pre-compile internal Go/CGO packages (`CGO_CFLAGS="-O2"`, `/tmp` tmpfs, cached Zig tarball + `zig-cache`) in parallel with `frontend-builder` (`UV_THREADPOOL_SIZE`), add `--local-all` (`npm run docker:build:all`) concurrent `linux/amd64` + `linux/arm64` builds, and default `LOCAL_COMPRESSION=auto` (`zstd` on containerd image stores).

## v3.0.3

- Land the P1–P3 performance batches from the full-codebase review: `LoadSettings` is cached per config snapshot with singleflight (`57.7 µs` → `0.62 µs`, 93×), `ClaimImageJobUnits` claims the whole free-slot budget in one write transaction and burst claims skip the COUNT+CTE precheck (per-unit progress writes `conc=8`: `962 µs`/`1705 allocs` → `554 µs`/`425 allocs`), vision previews use an event-driven weight semaphore, and gateway overhead drops `16.2%` (`5.59 µs` → `4.69 µs`) now that proxy prefixes, allowed hosts, origin and redaction secrets are derived once per config snapshot.
- SSE slot heartbeats stop running full-table expiry DELETEs and `Refresh` is best-effort, so lock contention no longer stalls or kills SSE connections; streamed preview frames build their data URL in one pre-sized buffer and the preview cache is a true 64 MB LRU bound.
- `readAllSized` pre-sizes from a known Content-Length and chat-completions image dedupe keys use `(kind, len, maphash digest)`, so large payloads are no longer copied through doubling growth or kept resident as base64 strings; `ListGenerateJobs` resolves its offset anchor with a 2-column projection, gallery import upserts prepare fixed SQL once per batch, and per-row DELETEs become chunked set deletes.
- The gaussian mask blur accumulates in float32 (`14.0 ms` → `7.8 ms`, `38.6 MB` → `21.8 MB` per 2048² mask), `VIPS_CONCURRENCY`/`VIPS_CACHE_MAX` make libvips knobs overridable, and media paths validate through snapshot-resolved symlink-free dirs instead of a per-request `Abs`+`EvalSymlinks` chain.
- Middleware fixed costs drop: the body-limit middleware publishes the buffered body on the request context (no second full copy), metrics counters are per-name atomics with 32-shard histograms, and SPA `index.html` is cached by `(mtime, size)` with in-place CSP nonce injection; agentclient accumulates streamed tool-call arguments in a byte slice, async poll caches its DNS validation, R2 sync invokes progress callbacks outside the mutex, and PGO benchmark coverage is expanded with `default.pgo` refreshed.
- Frontend: locales lazy-load, initial micro-chunks merge, prerendered modulepreloads are preserved, settled Markdown blocks are cached during agent streaming, and module prefetch decouples from Svelte mount with hidden-panel effects gated — homepage JS (gzip) `116.3 KiB` → `91.8 KiB` (`-21.1%`), JS chunks `70` → `39`, desktop LCP `-38.6%`, mobile LCP `-39.7%`.
- The runtime image moves to Alpine carrying only the vips loaders the service can reach: `249 MB` → `128 MB` with PNG/JPEG/WebP/GIF/TIFF/BMP/ICO/AVIF/HEIC/SVG decoding to identical thumbnails and the full Go suite passing on musl. arm64 CGO cross-compiles via `zig cc` instead of QEMU and the runtime rootfs is assembled natively, restoring loader-cache parity that QEMU-era arm64 builds silently lost (cold builds on 2 cores: amd64 `76s`, arm64 `79s`; incremental `10s`/`19s`).
- The deprecated python-shim healthcheck binary drops `5.83 MB` → `2.38 MB`; container images are built and published from the workstation (`deploy/docker-release.sh --push --promote-latest`) instead of GitHub Actions, CI gains an Alpine toolchain job plus a Dockerfile build job, and ~50 unreachable backend functions plus dead frontend code are removed after static analysis.

## v3.0.2

- Land the P0 performance batch from the 2026-12-04 review: gallery imports now stage validated archive members in `ImagesDir/.import-staging` instead of keeping every image in memory (peak per-import memory drops from the total-bytes ceiling of 1 GB to the largest single image), one ZIP open plus one metadata pass replaces three ZIP validations and 2-3 NDJSON scans, and crash leftovers are reclaimed by a 6-hour staging sweep.
- SSE fan-out now encodes each event payload once at publish time (`Event.Payload`/`Digest`/`Version`) and every subscriber appends a single-allocation frame, cutting per-subscriber frame cost from `6,696 ns`/`44 allocs` to `168 ns`/`1 alloc` with byte-identical wire frames.
- Paste-back reads the result dimensions from the container header instead of decoding 16 MB of pixels for the aspect guard (L8 p50 `255.24 ms` → `237.33 ms`), vision previews decode oversized images straight to the fitted size with one header parse per image, and JPEG alpha stripping moved into libvips.
- Parent image-job aggregation reads an 11-column projection instead of all 31 columns with 8 JSON decodes, fetches parent and units in one read transaction, no longer re-reads the row it just updated, and aggregates only when the last active unit lands, replacing O(units²) aggregate reads per job with O(1).
- Also includes the same-day refinements: progress-update `RETURNING` projection, bytes-based upstream SSE parsing without the temp-file detour, parallel inline base64 decoding, the progress `flushNow` channel, admission provider dedupe, and `/api/version/latest` singleflight.

## v3.0.1

- Add version-keyed `total_bytes` cache (`2s` TTL / `512` cap, invalidated alongside `countCache` and on `UpdateGalleryEntry` changes to `bytes`/`filename`) and push `bytes IS NOT NULL` into the inner `GROUP BY filename` subquery to hit covering index `idx_gallery_entries_filename_bytes`.
- Switch gallery keyset predicates across pagination, anchors, exports, batch deletes, and selection snapshots to SQLite row-value comparisons `(sort_seq, id) < (?, ?)` / `<=` / `>` / `>=`, and use inclusive cursor boundaries `(sort_seq, id) <= (?, ?)` / `>= (?, ?)` to eliminate the redundant second FTS5 probe for `has_prev`/`has_next` (falling back when a cursor row was concurrently deleted).
- Add Stride-3 covering trigram `AND` + `LIKE` post-filtering (`buildGalleryFilterPlan`, preserving exact FTS5 phrase matching for non-ASCII cased queries and `BuildGalleryFilterWhere` golden vectors), a selectivity-aware bounded-window co-routine (`LIMIT 800`), `total == 0` short-circuiting, incremental FTS5 segment merges (`VALUES('merge', 16)`), and pre-resolved directory hydration (`SafePathInResolvedDir`), cutting 10k FTS page/cursor p95 latency from `24.75ms`/`20.46ms` to `~1.1–1.7ms` and 100k deep-page warm p95 to `< 2ms`.

## v3.0.0

- Graduate the single-binary Go backend (`v3.0.0-beta.1`–`beta.6`) to stable `v3.0.0` with zero-downtime SQLite schema `v43` compatibility.
- Add a hybrid CGO thumbnail fast-path (`libpng16` / `libjpeg-turbo` / `libwebp` with SIMD-friendly 14-bit fixed-point `Lanczos3` and division-free premultiplied alpha) plus an optimized `vips_thumbnail_buffer` fallback and direct C file reads, lifting 2K RGBA PNG single-core throughput from `2.53 img/s` to `~9.3 img/s` (`3.7×` vs previous Go, `1.75×` vs Python Pillow) and multi-core throughput to `~37.6 img/s`.
- Consolidate `CompleteJobWithThumbnail` into a single atomic SQLite `WriteTx` in thumbnail background maintenance (`425e828`, `52849c1` also slimmed the Docker runtime image and sped up local/zstd Buildx iteration).

## v3.0.0-beta.6

- Fix `httpx.ClientPool` evicting direct (`""`) and active SOCKS5 proxy transports against each other under the shared `TimeoutUpstream` pool (preventing TCP/TLS/SOCKS5 keep-alive thrashing across upstream image generation, direct image URL downloads, and AI Assistant/Agent LLM calls), normalize/validate proxy URLs before locking so invalid proxies never evict healthy entries, switch cache hits to `sync.RWMutex` with lock-free `CloseIdleConnections()`, and add regression tests and benchmarks.
- Restore the `v2.0.1` `Allow: DELETE` response header on `/api/gallery` method-not-allowed responses (`d03e0f5`).

## v3.0.0-beta.5

- Consolidate Go backend wiring into a single `internal/app` composition root (`Container`), retire legacy Strangler proxy switches (`GO_UPSTREAM_URL` / `GO_ROUTES_DISABLE`), and simplify `api/gateway` and `cmd/gpt-image-panel`.
- Deepen `integrations/httpx` shared transport/client pooling and unlock `testhooks` test suites; un-invert the `integrations/upstream` ↔ `services/imagejobs` dependency boundary; type `R2Backup`/`NodeImage` settings with `OverallConfigReloader`.
- Unify OpenAI-compatible LLM clients under `integrations/llmclient`, migrate Prompt Optimizer orchestration to `services/assistant`, unify `ResolveExecutablePreset` and `schemas/generation` normalization, extract `services/gallery_jobs` and `PrepareEditInputs`, and thin HTTP routers.
- Refactor frontend gallery/collections/jobs/preview/settings stores around isolated factories and explicit ports, move generation/edit submission ownership into `generationSession`, extract stateless API helpers (`api/settings.ts`, `api/galleryJobs.ts`), and collapse URL parameter consumption into atomic `urlBootstrap.ts`.

## v3.0.0-beta.4

- Fix Agent image generation and edit tasks failing with `partial_images - Input should be greater than or equal to 1` (#16) by routing `runImage` through `generation.ParseGenerateObject` / `generation.ParseEditObject` (restoring `partial_images` defaults, `output_compression` normalization for JPEG/WebP, and pre-enqueue validation), with strengthened end-to-end Agent image tests.
- Remove retired `GRANIAN_WORKERS` forwarding from `docker-compose.yml` and document Docker bind mount permissions.

## v3.0.0-beta.3

- Fix upstream image extraction when `response_format=url` returns a `data:image/...;base64,` data URL in the `url` field (and strip accidental data URL prefixes in `b64_json`) instead of failing with `Only HTTPS URLs are allowed for image URLs`, while preserving strict HTTPS/SSRF validation for network URLs and redirects, sequential memory-bounded multi-image decoding, and `decoding_b64_json` progress reporting.

## v3.0.0-beta.2

- Close SSE streams at shutdown and reserve independent deadlines for HTTP draining, worker finalization, and SQLite heartbeat cleanup. Compose now allows a 30-second graceful stop.
- Coordinate all SSE connection quotas in SQLite across replicas. The in-process event bus remains available for single-instance event fan-out.
- Restore OpenAPI, Swagger UI, and ReDoc on the Go backend. Match v2.0.1 request coercion, JSON error details, extra-field ordering, and method errors covered by the differential replay.
- Run SVG rasterization with a scrubbed environment, Linux Landlock filesystem isolation, seccomp network restrictions, and bounded subprocess output.
- Speed up 2K masked edits with contiguous Gaussian convolution, eliminate repeated thumbnail probing for still images, and initialize libvips on the first image operation.
- Compare prereleases with SemVer precedence and check published image revisions against the Git tag. Add repeatable v2.0.1 HTTP replay and distinct L8 download, SSE stability, and quota checks.

## v3.0.0-beta.1

Pre-release cutover to the single-binary Go backend (Phases 6–7 of the backend migration). All HTTP endpoints, SSE streams, SQLite schema/migrations, background dispatchers, libvips image processing, and SVG rasterization run natively in Go (`gpt-image-panel`), with Python removed from the runtime image and Phase 7 native optimizations enabled behind per-item rollback switches (`plan/adr/`).

- **Zero-downtime data compatibility**: SQLite schema remains at version `43` with no new migrations, keeping `./data` and `./images` directly reversible to `v2.0.1` if needed.
- **Standalone Go CLI & deployment compatibility**: added `gpt-image-panel migrate` and `gpt-image-panel healthcheck`; preserves port `9090`, uid `1001`, all environment variables, `/health`, `/api/metrics`, `GRANIAN_HOST`/`GRANIAN_PORT` recognition (logging notices for ignored `GRANIAN_*` options and `GRANIAN_WORKERS>1`), and a temporary `/usr/local/bin/python` healthcheck shim (deprecated).
- **Auto-scaled concurrency & container quotas**: internal defaults for `ImageCPUConcurrency` (`clamp(procs/2, 2, 8)`), `ThumbnailCPUConcurrency` (`clamp(procs/2, 1, 4)`), `FileIOConcurrency` (`clamp(procs, 4, 16)`), and the SQLite read pool (`max(MaxActiveGenerateJobs/2+2, clamp(procs*2, 4, 16))`) scale with `GOMAXPROCS` (`GO_AUTO_CONCURRENCY_DEFAULTS=false` restores fixed defaults), `visionpreviews` enforces `ImageCPUConcurrency`, and startup reads cgroup v2/v1 limits to configure `GOMEMLIMIT` (85% of container limit) and `GOMAXPROCS` when unset (`GO_AUTO_CONTAINER_LIMITS=false` disables; ADR-0006).
- **Single-instance SSE fast paths**: added `worker_heartbeats`-backed single-instance detection (`InstanceTopology`), suspending SQLite SSE edge polling in `KeyedFeed` (`GO_SSE_INPROCESS_BUS=false` to revert) and tracking SSE connection slots in memory (`GO_SSE_INMEMORY_LIMITER=false` to revert) with automatic multi-instance SQLite fallback (ADR-0001, ADR-0002).
- **Progress write group commit**: coalesces concurrent `image_job_units` progress writes (`2ms` window, max batch `32`) into single SQLite transactions while preserving per-unit `claim_token` fencing (`GO_PROGRESS_GROUP_COMMIT=false` to revert; ADR-0003).
- **Precompressed static assets & `embed.FS` single binary**: added build-time `.br`/`.gz` precompression (`frontend/scripts/precompress.mjs`, excluding `index.html` for per-request CSP nonces), `Accept-Encoding` negotiation in `StaticHandler` (`GO_STATIC_PRECOMPRESSED=false` to revert), and optional `-tags embed_frontend` single-binary embedding (`EMBED_FRONTEND=false` at build time or `GO_STATIC_EMBEDDED=false` / explicit `FRONTEND_BUILD_DIR` at runtime; ADR-0005).
- **PGO build pipeline & verification**: added `BenchmarkPGOWorkload`, `backend-go/scripts/collect-pgo.sh`, baseline `backend-go/cmd/gpt-image-panel/default.pgo`, `GO_PGO` build arg (`auto` by default, `off` to revert), optional loopback-only `GO_PPROF_ADDR` profiling server (ADR-0004), `golangci-lint` + `depguard` CI checks, L7 live-backend Playwright E2E, and L8 Go/k6 performance benchmarks.

## v2.0.1

- Fix: normalize Prompt Optimizer, AI Assistant, and Agent upstream URLs consistently for `/chat/completions` and `/responses`, supporting both bare/versioned base URLs (such as `/v1beta/openai` or `/api/v3`) and full non-`/v1` endpoint paths without duplicating `/v1`.

## v2.0.0

Architecture release. The backend and frontend were restructured around deeper modules; there are no database migrations and no request or response schema changes, so upgrading from v1.9.x needs no migration.

- Fix: restoring a mask or markup layer for an edit whose primary source was a gallery reference image now verifies the reference's gallery id and hash instead of failing with 409; a mismatched id still returns 409.
- Fix: cancelling an edit job decides whether to keep its staged source files inside the cancel transaction, so a unit that is claimed while the cancel is in flight no longer loses the files it is still reading.
- Fix: saving settings validates a copy of the preset and every settings group before persisting any of them, so a rejected save (422) no longer leaves runtime settings or earlier groups changed.
- Image job admission is concentrated in one module that owns the preset, model, capability and size rules for generation, edits and the Agent; rejections still happen before any file is staged, leaving no temporary files behind, and the 50 MiB edit-input limit is defined once.
- Image job terminal states go through one transition that writes, publishes, trims and releases edit sources, and the repeated reservation cleanup is a single helper.
- The jobs-list, per-job, gallery and Agent event streams share one connection lifecycle (slot lease, refresh, TTL, keep-alive, release) and one keyed fan-out; the 429 response for exhausted stream slots is unchanged.
- Gallery background jobs (export, sync, import, NodeImage upload, AI analysis) are declared in one descriptor table with a shared terminal-state helper; payload field names are unchanged.
- API settings writes run inside one context manager that holds the reload guard and restores runtime state when a write fails.
- Frontend: the edit-source session (mask restore and apply, markup apply, discard notices) has a single owner; prompt-form capability rules live in one pure module shared by the form and by submit; the generation job lifecycle and its `/api/generate` endpoints live in a session module and an endpoint module instead of `Workspace.svelte`.

## v1.9.6

- Faster markup editing: cache primary image dimensions, add undo checkpoints that fold old history without losing visible marks, and reduce memory and copying in the backend markup pipeline with unified layer endpoints.
- Load job streams on demand, throttle rapid submissions, show static GIF thumbnails, de-duplicate reference images, and ask before applying markup over an existing mask; preview reference thumbnails and fall back when one is missing.
- Skip SVG files in filtered-gallery AI analysis and clarify SVG notices; linearize SVG validation, cache parses off the event loop, and harden SVG thumbnails.
- Bound archive collection scans with O(k) de-duplication, align the import metadata limit with 10,000 entries and the GIF size ceiling, and gate prompt optimizer endpoints on `ai_assistant.enabled`.
- Stabilize browser tests: provide Python for the edit-mask coverage probe in CI and wait for the settled auto-fill readout.

## v1.9.5

- Isolate edit preview tracking and preserve legacy single-image payloads cleanly across preview group updates.
- Surface backend job failures across sibling submissions in continuous generation groups instead of hiding errors behind an already selected result.
- Restore full-size single-image loading/streaming preview presentation in `PreviewPanel` and report the pending job's stage rather than the selected completed slot's stage.
- Include full member item ordering in collection reference responses so asset packs containing SVG or GIF entries can be reordered without HTTP 422, trim `asset_alias` whitespace before enforcing its length limit, guard `AssetPackPickerDialog` against out-of-order loads, and prevent `Escape` in inline alias editing from closing `CollectionsDialog`.
- Clean up staged `mask` and `markup` temp files when early edit validation fails, disallow Markup controls when only bare `gallery_reference` sources are selected, prune deleted gallery references from edit sources, support comparison for masked gallery reference edits, and preserve `complexity`, `frame_count`, `frame_duration_ms`, and `safety_identifier` on `regenerate()`.

## v1.9.4

- Generate continuously: repeated Generate clicks now append to one preview group instead of replacing the previous result, so earlier requests keep their place while new ones are in flight.
- Track every running job independently, with per-job streams, fallback polling and error isolation instead of a single tracked job.
- Keep the preview stable as results arrive: slots are identified by submission, unit and result rather than array position, the first automatic selection is kept when a later submission finishes, and a failed or cancelled unit stops loading immediately while its siblings keep generating.
- Multi-image edits reserve every requested unit, so streamed frames and loading feedback are no longer dropped after the first image.

## v1.9.3

- Add persistent reference asset packs with ordered gallery collections, multi-image edit references, Agent `@alias` mentions, and archive export and import.
- Support GIF output for reference-image edits, dated GPT Image 2.6 model snapshots, and `safety_identifier`.

## v1.9.2

- **UI refinement**: Styled the "API revised prompt" trace card and copy action in Lightbox, PreviewPanel, and JobHistory to grayed-out disabled states when AI Assistant is not enabled.
- **Dead code & redundant logic cleanup**:
  - Removed obsolete Prompt Optimizer health probe store states, drawer handlers, and unused translation keys left after unifying into the AI Assistant section.
  - Cleaned up unreferenced test imports, fixtures, and local variables across Playwright E2E and performance specs.
  - Cleaned up unused imports and variables in backend services, contract apps, and test contracts.

## v1.9.1

- Merged Prompt Optimizer settings into a single "AI Assistant" section sharing API connection and model settings while keeping all configuration options intact.
- Unified disabled UI state: when AI Assistant is not enabled, all AI-dependent features (PromptForm optimize & plan edit, AI assistant panel, quick-optimize floating trigger, header reverse prompt, gallery batch AI analyze, lightbox describe & analyze, failed job diagnosis) are consistently rendered in a grayed-out disabled state.

## v1.9.0

- Add GPT Image 2.6 Flare and Sunburst with independent complexity control, uploaded-markup edits, SVG and animated GIF generation, original-format downloads and gallery support. Existing default models and presets are retained.
- Persist new image parameters across jobs, reuse and recovery; require explicit support in custom provider mappings.
- Add static SVG validation, isolated thumbnail rendering and Cairo runtime dependencies. SVG costs remain incomplete when authoring-model charges are unavailable.

## v1.8.1

- **Bug fixes**:
  - Fixed undefined `logger` in gallery job SSE streaming error handler.
  - Removed redundant database query during agent conversation opening.
  - Fixed secret draft dirty check in settings drawer that failed to recognize registry secret references, preventing false-positive dirty states.
- **Dead code and logic cleanups**:
  - Backend: removed unused host list validator, float config schemas, pricing version constant, dead private IP ranges helper, unreachable aiohttp exception blocks, and obsolete temporary image/thumbnail writing helpers.
  - Frontend: deleted dead `agentStore.create` method, unused `batchJob` assistant store state and `promptFromGalleryImage` action, dead `agentBlocksText` utility, unreachable Escape keydown cascade in Workspace, and redundant `releasePointer` calls in Lightbox.
  - Cleaned barrel re-exports in maskDocument to keep mask image decoder decoupled from editor document.
- **Business logic consolidation**:
  - Unified assistant API path normalization with `normalize_assistant_api_path`.
  - Unified settings default coercion helpers for AI assistant and prompt optimizer settings.
  - Consolidated settings health badges and status labels under shared utility module.
  - Consolidated gallery page update logic with `applyLoadedGalleryPage` and unified selection batch request payload construction.
  - Consolidated `isAbortError`, `downloadBlob`, and image file detection utilities.
  - Extracted shared `requestPromptOptimize` helper across workspace and assistant components.

## v1.8.0

Implements the v1.7.0–v1.7.10 review (`reviews/`), findings R1–R11.

- **Security hardening — access gate, secret masking, headers.** A non-ASCII `access_key` no longer raises an unauthenticated 500 or escape the failed-attempt accounting (the comparison now uses bytes). A new process-wide `ACCESS_GLOBAL_MAX_ATTEMPTS_PER_MINUTE` (default 120, `0` disables) backstops the per-IP lockout against distributed brute force, and handler-set `Retry-After` is preserved on error responses. Stored plaintext API keys are shown only as a fixed mask (`********`) instead of leaking their first and last four characters. Responses now carry `Permissions-Policy` and `X-Frame-Options: DENY`, and `Strict-Transport-Security` is sent on HTTPS.
- **Security — environment credential references (R1).** A `${ENV_VAR}` API key is resolved only when that variable is declared in `SECRET_REGISTRY_JSON` (or by the operator's own `DEFAULT_API_KEY=${…}`-style startup settings) and the purpose, target origin and startup host allowlist match; undeclared names are rejected before the environment is read, at save time and at use time. Startup logs the names of persisted references that need migrating (never values). **Behavior change:** existing settings that use undeclared `${VAR}` references stop resolving until declared; `ALLOW_LEGACY_ENV_REFS=true` restores the old behavior while migrating (deprecated).
- **Agent tool safety (R2, R4).** A model round without a legitimate terminator (EOF, `length`, `incomplete`) never runs image tools; its text is kept and the turn fails with a clear message. Each turn persists an image-tool capability (`allow_image_tools`); a web-search turn defaults to discuss/search only, the composer shows a checkbox, and the runner refuses tool calls at the execution point.
- **Execution snapshot (R7).** An accepted turn stores a credential-free snapshot (endpoint, model, tool rounds, system prompt, search flags, image preset, capabilities). The run uses the snapshot; if the endpoint's origin changed meanwhile the turn fails instead of being sent elsewhere. Image jobs use the preset frozen at accept time. Legacy turns (no snapshot) keep using live settings.
- **Capacity (R3).** The global assistant request slot lease covers the full request deadline plus cleanup, is renewed by its owner while the request streams, and a lost lease aborts the request. New `renew_background_slot` is owner-fenced.
- **Image wait timeout (R5).** When the Agent stops waiting for an image job, the image stays pending and is settled later from the job's real outcome; rows older versions marked failed only because of the wait timeout are repaired on read.
- **Hardening (R6, R9, R10).** `submit.idempotency_header` rejects authentication and transport headers (case-insensitive); `before_seq` is bounded to SQLite integers (422 instead of 500); JSON bodies are no longer buffered for unauthenticated callers and are read under idle/total deadlines (`REQUEST_BODY_IDLE_TIMEOUT_SECONDS`, `REQUEST_BODY_TOTAL_TIMEOUT_SECONDS`, 408 on timeout).
- **Dependencies and CI (R8, R11).** `multidict` 6.9.1 (GHSA-54p9-h82j-f925), `source-map-js` patch update. The remaining `npm audit` entries (`braces`, `postcss-selector-parser` via Tailwind 3) are build-time only and need the separate Tailwind 4 migration. A new `Verify` workflow (backend tests, `pip-audit`, frontend check/unit/build/budget/audit, Agent and settings browser tests) gates `release-image.yml`.
- **Internal refactors, behavior unchanged.** Agent tool/image execution moved to `agent_tool_executor`; `repositories/agent` and `schemas/provider` became packages with re-exporting facades; image unit lease/progress handling moved to `image_unit_session` and parent aggregation to `image_job_aggregate`; preset export/import to `preset_package`; Agent model stream types and parsers to `agent_types`/`agent_parsers`; the frontend Agent store now delegates to pure reducers (`agentState`) and a stream controller (`agentStream`) with lifecycle tests.

## v1.7.10

- The `?apiUrl=` link banner now shows the destination host prominently and warns to enter an API key only for a trusted host.
- Request body limits no longer scan routes for GET/HEAD/OPTIONS requests, and per-path limits (`/api/import`, `/api/edits`, `/api/assistant/image/prompt`) match whole path segments instead of any string prefix.
- The upstream `User-Agent` (previously hard-coded in four places) is read from the new `UPSTREAM_USER_AGENT` setting; the default stays `opencode`.
- Internal refactor, behavior unchanged: `run_async_provider` is split into resume, submit, poll and result-fetch helpers with a single poll backoff and one result/cancel URL resolver. `run_claimed_image_unit`, `create_turn` and the generation/edit API pair were deliberately not touched.
- Validation: 889 backend tests pass (22 skipped); `svelte-check` and the 182 frontend unit tests pass; the two prefill-banner browser tests pass. The full browser suite was not run for this release.

## v1.7.9

- Agent image aliases such as `@第N轮图M` accept at most 10 digits per number in the shared mention pattern; longer digit runs stay plain text instead of raising from Python's integer-conversion limit while building turn context. The branch-selection path keeps its explicit "not on this branch" error.
- Async provider checkpoints and the job diagnostics summary no longer carry `poll_count`, which was always 0; per-event poll counts remain in the diagnostics records.
- Redaction logs one warning (exception class only) when the registered-secret lookup fails, instead of silently skipping it. Explicit and pattern-based redaction still apply.
- Removed dead code: the unused `image_id_factory` edit parameter, `UnitDiagnostics.record_download`, the `_select_task_id` alias and unused imports. A new Lint workflow keeps the cleaned modules free of unused imports and variables.
- Review notes and the remaining hardening and refactoring phases are tracked in `plan/v1.7.9-review-cleanup-plan.md`.
- Validation: 887 backend tests pass (22 skipped); `svelte-check` and the 182 frontend unit tests pass. Browser tests were not run for this release.

## v1.7.8

- Security review of v1.7.0–v1.7.7: resumed async submits reuse the checkpoint's original idempotency key, and legacy checkpoints cannot send current preset credentials to a different origin. Mapped request queries now pass the existing HTTPS, allowlist, DNS and peer-IP checks while preset base URLs remain query-free.
- Resolved preset and proxy credentials are redacted from upstream diagnostics, persisted errors and failure tracebacks. Diagnostic metadata and snapshot keys are bounded, record limits count UTF-8 bytes, and even the smallest configured diagnostic payload stays within its byte budget.
- JSON body buffering coalesces tiny ASGI frames to prevent memory amplification. Oversized branch image-alias numbers return 422 before integer conversion. Multipart provider uploads close file handles on setup failure or cancellation, and hanging polls cannot exceed the persisted deadline.
- Dependency hardening raises the aiohttp, AnyIO and urllib3 minimum versions, updates the production lock and upgrades Vitest with compatible frontend transitive fixes. Tailwind 3's development-only braces dependency still has an upstream advisory without a compatible patch; Tailwind 4 would require a browser-compatibility migration.
- Gallery modifier-selection browser tests use the platform's Control/Command modifier, including macOS.
- Validation: 885 backend tests, 182 frontend unit tests and 209 browser tests pass; 22 backend and 3 browser tests are skipped. Frontend diagnostics, production build and bundle budgets pass. Production Python and frontend dependency audits report no known vulnerabilities.

## v1.7.7

- Phase 6: Agent replies render GFM headings, lists, tables, code and links, including unfinished streaming syntax. Raw HTML is escaped, Markdown images remain text, and links allow only credential-free HTTP(S) URLs. Marked is pinned and loads with the lazy Agent view.
- Phase 6: edit a historical message or regenerate its answer to create a sibling turn while keeping the original path and gallery results. A separate selected-path pointer survives reloads; switching paths creates no model request and does not cancel active work. Context, pagination and image references follow ancestors of the selected/executing turn. Stable reference labels stay unchanged while displayed round numbers follow path depth; another branch's images require an explicit Gallery attachment.
- Migration 37 preserves old linear conversations as parent-linked paths and adds the selected turn and revision. Branch selection uses `PATCH /api/agent/conversations/{id}/branch` with `expected_revision`; turn admission accepts `action`, `source_turn_id` and `branch_revision`. Stale tabs receive 409, uncertain client retries reuse the same `client_turn_id`, and replay remains available after configuration changes.
- Phase 7: optional native Responses `web_search` is off by default. Both `agent_web_search_enabled` and the endpoint/model declaration `agent_web_search_supported` must be enabled under AI Assistant, with `/v1/responses`. Unsupported settings are explained before submission and rejected at admission with 422. Migration 38 freezes search permission per turn; search calls count toward the Agent tool budget and no failure triggers a retry with search silently disabled.
- Native search progress and upstream URL annotations persist in separate message blocks and replay over SSE. Sources retain title, safe URL, quoted span and Unicode citation positions, with inline references and a collapsible list restored on reload/path selection. Sources included in later context follow the same branch and history budget; ordinary model-written links do not become source metadata. Search cancellation, transport failures and malformed citations have focused coverage; live-provider search validation remains a separate integration check.

## v1.7.6

- Streaming previews now support the Responses image-generation tool and batches of 1–10 queued units. Per-unit/output-call slots retain independent previews and final images; terminal unit statuses prevent delayed frames from returning. Responses output completion, response completion/failure, malformed SSE, cancellation and JSON final responses are handled without automatic paid resubmission; usage is recorded once per response.
- Slow preview subscribers retain one latest frame per slot. Preview data remains process-local and bounded; terminal units and jobs release cached frames. Migration 36 adds parent unit statuses and Agent ownership (`unit_statuses_json`, `agent_turn_id`, `agent_conversation_id`) while preserving old jobs.
- Queued generation and edit tasks freeze non-secret provider settings before execution. Credentials remain live; a changed API origin explicitly fails the task. Existing remote checkpoints and provider_config v1/v2 recovery continue to apply.
- Gallery gains desktop rectangle/modifier selection, deliberate horizontal touch selection and a collection overview with batched cover filenames. Vertical scrolling remains available, one swipe toggles once, and filtered selection tokens survive card gestures and page-selection attempts.
- Lightbox supports pinch zoom, enlarged panning, double tap and long-press download/favorite/edit actions, including single-image galleries. Gesture state resets between images; Escape closes the action menu first.
- Browser completion notifications are opt-in and require supported secure-context browsers. Background completion is summarized once per parent image task or Agent turn; Agent child jobs do not create separate notices. Bounded shared history and Web Locks coordinate tabs/replays, permission denial leaves the preference off, and clicking a notice opens its result or conversation.
- Updated English, Simplified Chinese and Traditional Chinese documentation, the Phase 0–5 audit and regression coverage. Added a reproducible synthetic preview-retention benchmark; frontend budget changes record measured increments. Real-provider and physical touch-device checks remain separate manual validation.

## v1.7.5

- Generic provider protocol (phase 3): v2 mappings gain `"mode": "sync"` (submit response carries the images directly; `poll`/`cancel` omitted) alongside the full async task flow, `submit.method`/`poll.method` with GET/POST whitelists, and query-parameter templates (`submit.query`/`edit_submit.query` from the submit variables, `poll.query` from `{{task_id}}`). A GET submit must have an empty body; a POST poll sends an empty JSON object.
- Provider image edits: an `edit_submit` section declares edit capability. Multipart edits stream the panel's validated reference images and mask as file parts (`files.images`/`files.mask`); JSON edits inline `{{reference_images}}` (bounded data-URL list, 24 MiB decoded budget) and `{{mask}}`. Edits reuse upload validation, mask preprocessing, cancellation, source reservation and result paste-back; a mapping that cannot carry a provided mask is rejected before submit instead of silently dropping it.
- Provider capabilities: the mapping's shape is resolved into one capability view (`generate`, `edit`, `mask`, `stream`, `transparent_background`, `formats`) shared by queue admission and the UI. `background: transparent` and undeclared output formats are refused before submit with a clear reason (`capabilities.transparent_background`/`capabilities.formats` declare support; transparent auto-detects from `{{background}}` usage); `stream` stays reserved. Chroma backgrounds are now available for mapped generation (the provider receives the opaque background and keyed prompt; the panel keys the color locally). `supports_mask` for async presets follows the mapping's mask capability, so the mask editor appears only when the mask reaches the provider. Settings responses publish `provider_capabilities` per preset, the mapping validator returns the resolved set, and the prompt/placeholder/docs cover the new fields.
- Running tasks keep the mapping snapshot taken at submit (now also for sync and edit submits), so editing a preset's `provider_config` never changes what an in-flight or recovered task sends.

## v1.7.3

- Custom async providers: an API preset can now use `provider_kind: async_json` with a declarative `provider_config` JSON mapping (submit → poll → fetch result) instead of the OpenAI paths. No specific provider is built in; the Settings editor shows a neutral skeleton and the README documents every field. Request bodies use a fixed set of `{{placeholders}}` (fields whose variable has no value, such as `width` for size `auto`, are omitted) and responses are read with a small JSONPath subset; nothing is evaluated as code.
- The mapping never holds credentials: the preset's API key is sent as `header: scheme key` (`Authorization` or `X-API-Key`; `Bearer`, `Key`, `Token` or none). Status, result and cancel URLs come from upstream responses and must share the preset API URL's origin and pass the SSRF and peer-IP checks; images are downloaded without credentials and errors are redacted. Timeouts and cancellation send a best-effort remote cancel.
- Async providers do not support image edits, streaming previews or local chroma removal (rejected at admission with a clear error), and masks are forced off. A lease that expires mid-task resubmits the task because the remote task id is not persisted. The preset health check validates the mapping and probes the submit URL without submitting a task. The engine is covered by fake-session tests only.
- Migration 33 adds `provider_kind` (default `openai`) and a nullable `provider_config` to `api_presets`; existing presets are unchanged.
- URL quick fill: opening `/?apiUrl=https://…&apiModel=…` offers to create a new preset with that URL and model. Nothing is saved until the user confirms, the API key stays empty, and the parameters are removed from the address bar immediately. Only `https` URLs are accepted, credentials are never read from the URL, and the parameter is `apiModel` because `?model=` is the gallery filter.

## v1.7.2

- Agent turn admission now reserves capacity before database waits, including pending creates in the per-worker `AGENT_MAX_ACTIVE_TURNS` limit. Idempotent replays remain available at capacity, and request cancellation completes admission so queued turns receive a runner.
- Assistant slot acquisition uses one deadline for local semaphore waits, SQLite attempts and retries. Late leases are released after timeout or cancellation; the deadline does not shorten an admitted model request.
- JSON body limits follow registered route declarations even with absent or incorrect Content-Type, including chunked bodies rejected before parsing with 413. Agent `after` cursors must fit a nonnegative SQLite 64-bit integer (422 otherwise); invalid or non-ASCII Last-Event-ID values are ignored and synthetic terminal cursors cannot overflow.
- Stale-turn cleanup rechecks expiration inside its write transaction. Lost or expired execution leases stop the Agent and fence business writes; interruption, cancellation, shutdown and failures clean up pending jobs and edit-source staging files while preserving established terminal states and gallery images. Text snapshots track modification versions and retry failed writes without losing changes made during persistence.
- Vision previews use the bounded image/file executors and a separate strict `VISION_PREVIEW_MEMORY_BUDGET_MB` budget (256 MiB per process by default, range 32–16384, configurable in Overall Config). Estimates use decoded pixels × 16 plus three preview byte limits, with JPEG draft dimensions. Oversized Agent previews are skipped without removing text references or original images; direct Assistant analysis returns 400 if a preview cannot fit.
- Preview loading uses an ordered window of at most three items and stops scheduling at byte/image limits; tool results load at most four successful previews. Concurrent cache misses share a decode unaffected by caller cancellation. Cache keys include file state and all preview safety settings; clear operations fence older fills, and the 32-entry / 15-minute / 24-MiB LRU accounts for retained data-URL string memory, expires old entries and does not cache oversized entries.
- Added resource/cache counters and gauges, boundary regressions, and reproducible cold/hot/shared/distinct preview benchmarks. No SQLite migration is required.

## v1.7.1

- Security hardening for Agent mode: message text and attachments are validated against the configured limits in the request schema, oversized Last-Event-ID cursors are ignored instead of raising, edit-source temp files only reuse known image suffixes, and the startup sweep no longer deletes staging files a running turn may still use. All `AGENT_*` overall-config overrides now have upper bounds.
- Agent runner reliability: tool calls per model round are capped, a saturated AI Assistant concurrency pool fails the turn after a bounded wait instead of holding it open, background tasks are awaited on turn teardown, and the SSE tail closes cleanly on backend errors so the browser can reconnect.
- Agent performance: turn events are written in batches with caller-owned sequence numbers, block snapshots persist on the existing 1s cadence, idle stale-turn sweeps no longer take the write lock, and migration 32 adds image-order, pending-image and finished-turn indexes. Vision previews are cached in-process (bounded LRU) and loaded concurrently, the model request body is serialized off the event loop, and conversation detail only returns image references for the messages in the page.
- Agent web UI: returning to a tab resumes the event stream from the last applied event instead of replaying the turn, cancel leaves the "stopping" state through a status-poll fallback, stream frames paint once per animation frame, recovery attempts reset per conversation, and an abandoned reply is marked interrupted.

## v1.7.0

- Agent conversation mode: a Studio/Agent switch in the header opens a multi-turn chat in which the model plans and creates images. Enable it under Settings → AI Assistant; it reuses the Prompt Optimizer endpoint and needs a model that supports function calling (chat/completions or responses).
- The Agent calls `generate_image_batch` (independent images run concurrently) and `continue_generation` (a later round for images that depend on earlier ones). Every image goes through the normal job queue, so presets, keys, concurrency limits, cost tracking, webhooks, and the gallery all apply. Referencing an earlier image with `@round-N-image-M` (or `@第N轮图M`) edits it instead of generating from scratch.
- Conversations, turns, messages, and image references are stored in SQLite (migration 31). Turns run in the background and record replayable events, so a reload, a second tab, or another worker can follow a reply (`GET /api/agent/turns/{id}/events`, resumable with `?after=` or `Last-Event-ID`). Stop cancels the turn and its queued image jobs; a turn whose worker died is marked interrupted.
- Deleting a conversation keeps its gallery images. Deleting a gallery image marks it as deleted in the conversation and hides it from `@` suggestions.
- New `AGENT_*` limits (also in Overall Config and `.env.example`) cap conversations, turns, message and prompt length, attachments, images per batch and per turn, history images, tool rounds, and concurrent turns.
- The main stylesheet budget in `bundle-budget.mjs` is raised from 12.9 to 13.3 KiB for the new view's utility classes.

## Unreleased

- Mask edge smoothing now only adds editable pixels; it never removes a painted area.
- Automatic gap filling is enabled by default in the mask editor. The added area is visible in the preview and coverage readout.
- Imported soft alpha masks treat pixels with alpha below 128 as editable. Black and white masks use white as the editable area; same-ratio masks can be scaled on import.
- Masked edits paste the model result back onto the primary image by default. The final result reports whether paste-back was applied or why it was skipped; the switch can be turned off for each edit.
- The preview of a masked edit can switch between the final result and the primary image used for that request.
- The paste-back drift guard now compares red, green, and blue separately, so a color shift that leaves luminance unchanged is also caught.
- Async provider recovery: image job units now persist a remote checkpoint (task id, status/result/cancel URLs, submit phase, absolute poll deadline, idempotency key, mapping snapshot and upstream origin) under the unit's claim fence. A recovered unit resumes polling instead of submitting the task again, the poll deadline survives restarts, and takeover retries are bounded by an independent recovery count (default 5) rather than the generation attempt limit. A submit whose result was never recorded is marked `interrupted` with a `submit_unknown` diagnostic and is never resubmitted automatically; an upstream that accepts an idempotency header can be re-submitted under the same stable key. Lease loss no longer cancels the remote task; user cancellation still sends a best-effort remote cancel. Transient poll failures (429/5xx/network) back off within the deadline, while 4xx terminal errors fail the unit immediately. Migration 34 adds `remote_json`, `checkpointed` and `recovery_count` to `image_job_units`.
- Result idempotency: gallery results are identified by unit + result index (`uuid5`), so replaying a query, download or terminal write upserts the same row; a `results_ready` checkpoint lets a recovered worker finish the terminal write without touching upstream again.
- Provider mapping v2 (minimal contract for this phase): `version: 2` adds `poll.task_id_path` with `url_template` (and the same for result/cancel), rendered as a plain path with the task id percent-encoded as one segment, plus optional `submit.idempotency_header`. Version 1 mappings continue to work unchanged; mappings without a `version` still parse as v1.
- Mapping authoring assistance: Settings exposes “Copy mapping prompt” (a versioned prompt describing the schema, variables, JSONPath subset and credential rules) and live validation of the pasted mapping with field-path errors. Pasting sample submit/poll/result responses verifies task-id, status and image extraction locally — no upstream request is made; previews are redacted and truncated.
- Preset import/export: export the selected preset as a versioned, secret-free JSON package, import one from a file or clipboard with a preview that lists duplicates, mapping errors and missing credentials, and share a preset as a `?preset=` base64url link (24 KiB decoded limit) that is parsed once and removed from the address bar. Import is atomic (validation happens before any write), defaults to creating new presets, and updating an existing preset (or reusing its API key) requires an explicit choice. New endpoints: `POST /api/settings/presets/export`, `POST /api/settings/presets/import/preview`, `POST /api/settings/presets/import`, and `PUT /api/settings/presets/order` for drag/keyboard preset ordering persisted in SQLite.
- Diagnostics: failed async units keep a bounded (64 KiB), redacted record of the submit/poll/result stages (HTTP status, redacted response snapshots, failed mapping path, truncation markers) in `image_job_units.diagnostics_json` (migration 35). Job history gains a Diagnostics panel with per-unit recovery state and a “Copy diagnostics” action; snapshot previews omit credentials, signed URL queries, image base64 and oversized arrays. Parameter tracing now labels API-reported size/quality as matching, differing, or not reported, without inferring ignored parameters from missing data.
- Vendor-neutral framing: the README documents the v2 mapping and recovery guarantees; no provider-specific template is built in.

## v1.7.3
