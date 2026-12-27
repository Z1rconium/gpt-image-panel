# Configuration reference

Copy `.env.example` to `.env` for the common settings. Compose forwards only the names in the table when they are defined in the shell or the project `.env`; an absent name is omitted so the application or image supplies its default. A deliberately empty value is passed as empty and may be invalid for numeric settings. Shell values take precedence over the project `.env`. Restart containers after environment changes.

Web Settings and Overall Config can persist overrides for supported settings; persisted values may take precedence over environment values as described in the README. Secret values should be supplied privately. Custom environment variables referenced by `SECRET_REGISTRY_JSON` must also be explicitly added to the Compose service’s `environment` list.

| Environment variable | Purpose | Default when unset |
|---|---|---|
| `DEFAULT_API_URL` | Default API base URL. | empty |
| `DEFAULT_API_KEY` | Default API key. | empty |
| `DEFAULT_API_PATH` | Default upstream route. | `/v1/images/generations` |
| `DEFAULT_RESPONSES_MODEL` | Fallback Responses API model. | `gpt-5.4` |
| `DEFAULT_UPSTREAM_SOCKS5_PROXY` | Global SOCKS5 proxy. | empty |
| `APP_VERSION` | Version override shown by /api/version. | `VERSION file (fallback v0.0.0)` |
| `GITHUB_REPO` | GitHub owner/repo used for update checks. | `Z1rconium/gpt-image-linux` |
| `ENABLE_VERSION_CHECK` | Enable latest version checks. | `true` |
| `ENABLE_METRICS` | Enable /api/metrics. | `false` |
| `ENABLE_NGINX_ACCEL_REDIRECT` | Return X-Accel-Redirect for authorized image files when an nginx internal alias is in front. | `false` |
| `PUBLIC_IMAGE_BASE_URL` | Optional public/CDN base URL for gallery image bytes. | empty |
| `PUBLIC_THUMBNAIL_BASE_URL` | Optional public/CDN base URL for generated gallery thumbnail bytes. | empty |
| `ALLOW_PLAINTEXT_SECRETS` | Deprecated; web-managed literal secrets are disabled. | `false` |
| `ALLOW_LEGACY_ENV_REFS` | Deprecated compatibility switch: allow ${ENV_VAR} references that are not declared in SECRET_REGISTRY_JSON. | `false` |
| `PROMPT_OPTIMIZER_ENABLED` | Enable prompt optimizer. | `false` |
| `PROMPT_OPTIMIZER_API_URL` | Optimizer endpoint URL. | empty |
| `PROMPT_OPTIMIZER_API_KEY` | Optimizer API key. | empty |
| `PROMPT_OPTIMIZER_MODEL` | Optimizer model. | `gpt-4o-mini` |
| `PROMPT_OPTIMIZER_TIMEOUT_SECONDS` | Optimizer timeout. | `60` |
| `AI_ASSISTANT_ENABLED` | Enable AI Assistant tools. | `true` |
| `AI_ASSISTANT_VISION_MODEL` | Assistant vision model. | `gpt-4o-mini` |
| `R2_BACKUP_ENABLED` | Enable R2 backup. | `false` |
| `R2_ENDPOINT_URL` | R2 endpoint URL. | empty |
| `R2_BUCKET_NAME` | R2 bucket name. | empty |
| `R2_REGION` | R2 region. | `auto` |
| `R2_KEY_PREFIX` | R2 key prefix. | `gallery/` |
| `R2_SYNC_INTERVAL_HOURS` | Scheduled R2 sync interval in hours; 0 disables automatic sync. | `0` |
| `R2_ACCESS_KEY_ID` | R2 access key ID. | empty |
| `R2_SECRET_ACCESS_KEY` | R2 secret access key. | empty |
| `NODEIMAGE_API_KEY` | NodeImage API key. | empty |
| `ACCESS_KEY` | Shared key for one workspace; no per-user accounts or isolation. Do not share with untrusted users. | empty |
| `ALLOW_UNAUTHENTICATED` | Allow startup without access key; logs a warning because non-health APIs are unauthenticated. Trusted loopback/local testing only. | `false` |
| `ACCESS_KEY_COOKIE_NAME` | Access cookie name. | `__Host-gpt_image_access` |
| `ACCESS_COOKIE_SECURE` | Set Secure on access cookie. | `true` |
| `ACCESS_MAX_FAILURES` | Failed access attempts before lockout. | `5` |
| `ACCESS_LOCKOUT_SECONDS` | Access lockout duration. | `300` |
| `ACCESS_GLOBAL_MAX_ATTEMPTS_PER_MINUTE` | Process-wide ceiling on /api/access attempts per rolling minute; 0 disables. | `120` |
| `TURNSTILE_ENABLED` | Enable Cloudflare Turnstile for the access gate. | `false` |
| `TURNSTILE_SITE_KEY` | Turnstile public site key. | empty |
| `TURNSTILE_SECRET_KEY` | Turnstile secret key. | empty |
| `IP_ALLOWLIST` | Client IP/CIDR allowlist. | empty |
| `TRUST_PROXY_HEADERS` | Trust reverse-proxy headers. | `false` |
| `TRUSTED_PROXY_IPS` | Trusted reverse proxy IP/CIDR list. | empty |
| `PUBLIC_ORIGIN` | Canonical browser origin. | empty |
| `ALLOWED_HOSTS` | Host / X-Forwarded-Host allowlist. | empty |
| `CSRF_ORIGIN_CHECK_ENABLED` | Reject unsafe requests without valid Origin, Referer, or same-origin fetch metadata. | `true` |
| `UPSTREAM_USER_AGENT` | User-Agent sent to the upstream service. | `opencode` |
| `WEBHOOK_SIGNING_SECRET` | Webhook signing secret. | empty |
| `MAX_FILE_SIZE_MB` | Max uploaded/downloaded image size. | `50` |
| `MASK_PASTE_BACK_DEFAULT` | Paste masked edit results onto the primary image by default. | `true` |
| `MAX_ACTIVE_GENERATE_JOBS` | Concurrent generation/edit jobs. | `2` |
| `MAX_QUEUED_GENERATE_JOBS` | Additional queued jobs before 429. | `20` |
| `AGENT_MAX_TURNS_PER_IP_PER_MINUTE` | New Agent turns per client IP per rolling minute, shared across workers via SQLite. Set to `0` to disable. Idempotent replays do not consume admission slots. | `60` |
| `AGENT_MAX_TRACKED_IMAGE_COST_USD_PER_DAY` | Estimated image cost per IP for turns accepted in the last 24 hours. Set to `0` to disable. Excludes model fees and unknown prices. In-flight work may exceed the limit. The background worker removes expired IP records in batches. Disabling both limits stops new records. | `100` |
| `IMAGES_DIR` | Generated image directory. | `./images` |
| `THUMBNAILS_DIR` | Thumbnail directory. | `IMAGES_DIR/thumbs` |
| `MASKS_DIR` | Directory containing stored masks. | `IMAGES_DIR/masks` |
| `DATA_DIR` | Runtime data directory. | `./data` |
| `DATABASE_FILE` | SQLite database path. | `DATA_DIR/app.sqlite3` |
| `SECRET_REGISTRY_JSON` | JSON secret registry mapping IDs to environment references and purpose/origin bindings. | empty |
| `CDN_SIGNING_SECRET` | Signing key for CDN image URLs. | empty |
| `CDN_URL_TTL_SECONDS` | Signed CDN URL lifetime in seconds, clamped to 30–3600. | `300` |
| `IMAGE_COST_RATES_JSON` | JSON model-to-rate mapping for cost estimates. | empty |
| `LOG_DIR` | Application log directory. | `DATA_DIR/logs` |
| `LOG_LEVEL` | Application logging level. | `INFO` |
| `LOG_RETENTION_HOURS` | Log retention in hours. | `24` |
| `TURNSTILE_TIMEOUT_SECONDS` | Turnstile verification timeout in seconds. | `5` |

For custom cost estimates, rates are USD per million tokens, for example:

```json
{"my-model": {"text_input_per_million": 5, "image_input_per_million": 10, "image_output_per_million": 40}}
```

## Image and build inputs

- `GPT_IMAGE_PANEL_IMAGE`: Compose image selector; defaults to `ghcr.io/z1rconium/gpt-image-linux:v3.0.6`.
- SVG thumbnails use a Linux Landlock and seccomp sandbox. The host kernel and container profile must allow the Landlock syscalls. The renderer fails closed when it cannot set the policy.
- Release images are published from a workstation: `deploy/docker-release.sh --push --promote-latest` builds both platforms on the persistent `gpt-image-linux-builder` and pushes `${IMAGE}:${TAG}` (`TAG` from `VERSION`) plus `:latest`. No CI workflow builds or pushes container images.
- Docker build arguments `GO_BASE_IMAGE`, `RUNTIME_BASE_IMAGE`, and `NODE_BASE_IMAGE` override the Go 1.24 Bookworm, Debian Bookworm slim, and Node 24 Alpine base images respectively; see `Dockerfile`. `APP_VERSION` and `VCS_REF` build arguments set image labels. Docker Bake also accepts `IMAGE` and `TAG`; see `docker-bake.hcl`.

## Legacy Granian & healthcheck compatibility

Since `v3.0.0`, the backend runs as a single multi-core Go binary (`/usr/local/bin/gpt-image-panel serve`). For drop-in compatibility with existing deployments:

- `GRANIAN_HOST` (default `0.0.0.0`) and `GRANIAN_PORT` (default `9090`) continue to configure the HTTP listen address.
- `GRANIAN_WORKERS` is accepted without error; values `> 1` log a one-time notice because the single Go process already utilizes all CPU cores. Any other `GRANIAN_*` variables are ignored with a one-time startup warning.
- Compose healthchecks should use `["CMD", "/usr/local/bin/gpt-image-panel", "healthcheck"]`. A minimal Go-backed `/usr/local/bin/python` shim remains temporarily in the image solely to handle legacy `python -c "import urllib.request; urllib.request.urlopen('http://localhost:9090/health')"` healthchecks while logging a deprecation warning.

Outbound host allowlists and internal tuning environment overrides were removed. Public-network URL validation and credential purpose/origin binding still apply. Retired database rows are preserved but ignored.

## Go runtime optimizations & rollback switches

Starting after `v3.0.0` (Phase 7 Go-native optimizations), internal runtime concurrency defaults scale automatically with `GOMAXPROCS` and single-binary / single-instance fast paths are enabled by default. Every optimization has an explicit environment rollback switch:

- `GO_AUTO_CONTAINER_LIMITS` (default `true`): detects container cgroup v2/v1 memory and CPU quotas at startup when `GOMEMLIMIT` / `GOMAXPROCS` are unset, applying `GOMEMLIMIT = 85% * memory_limit` (leaving 15% headroom for libvips/SQLite CGO) and `GOMAXPROCS = min(NumCPU, cpu_quota)`. Set `false` to disable automatic container quota detection.
- `GO_AUTO_CONCURRENCY_DEFAULTS` (default `true`): scales internal defaults from `runtime.GOMAXPROCS(0)` — `ImageCPUConcurrency` (`clamp(procs/2, 2, 8)` vs `2`), `ThumbnailCPUConcurrency` (`clamp(procs/2, 1, 4)` vs `1`), `FileIOConcurrency` (`clamp(procs, 4, 16)` vs `4`), and SQLite read pool size (`max(MaxActiveGenerateJobs/2+2, clamp(procs*2, 4, 16))` vs `max(4, MaxActiveGenerateJobs/2+2)`). Set `false` to restore fixed `v3.0.0` defaults.
- `GO_SSE_INPROCESS_BUS` (default `true`): when `worker_heartbeats` shows only this instance active, `KeyedFeed` delivers SSE updates purely in-process with zero SQLite edge polling (automatically falling back to SQLite polling if a peer joins). Set `false` to force SQLite edge polling.
- `GO_SSE_INMEMORY_LIMITER` was retired in beta.2. SSE connection limits use shared SQLite slots for every replica.
- `GO_PROGRESS_GROUP_COMMIT` (default `true`): coalesces concurrent `image_job_units` progress writes (`2ms` window, max batch `32`) into single SQLite transactions while preserving per-unit `claim_token` fencing. Set `false` for one transaction per progress write.
- `GO_STATIC_PRECOMPRESSED` (default `true`): serves precompressed `.br`/`.gz` static asset sidecars (excluding `index.html` and `Range` requests). Set `false` to serve uncompressed files / dynamic gzip only.
- `GO_STATIC_EMBEDDED` (default `true`): when built with `-tags embed_frontend`, serves embedded `frontend/build` assets unless `FRONTEND_BUILD_DIR` is explicitly set. Set `false` to force serving from disk (`./frontend/build`).
- `GO_PPROF_ADDR` (default empty): optional loopback-only listen address (e.g. `127.0.0.1:6060`) exposing `/debug/pprof/*` for CPU/heap profile capture; non-loopback addresses are rejected.
- Docker build arguments (`Dockerfile` / `docker-bake.hcl`): `GO_PGO` (default `auto`, set `off` to disable profile-guided optimization using `backend-go/cmd/gpt-image-panel/default.pgo`) and `EMBED_FRONTEND` (default `true`, set `false` to omit `-tags embed_frontend`).
