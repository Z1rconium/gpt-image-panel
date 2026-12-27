<div align="center">
  <br />
  <img src="frontend/static/favicon.svg" alt="GPT Image Panel logo" width="128" height="128" />

  <h1>GPT Image Panel</h1>

  <hr />

  <p>
    <strong>Self-hosted GPT-compatible image generation and editing panel.</strong>
  </p>

  <p>
    <a href="#english">English</a> ·
    <a href="./README.zh-CN.md">简体中文</a> ·
    <a href="./README.zh-TW.md">繁體中文</a>
  </p>

  <p>
    <img alt="CI passing" src="https://img.shields.io/badge/CI-passing-2cc653?logo=github&logoColor=white" />
    <img alt="Release v3.0.6" src="https://img.shields.io/badge/release-v3.0.6-0e8dcc" />
    <img alt="Go 1.24" src="https://img.shields.io/badge/Go-1.24-00ADD8?logo=go&logoColor=white" />
    <img alt="Node.js 24" src="https://img.shields.io/badge/Node.js-24-339933?logo=node.js&logoColor=white" />
    <img alt="SvelteKit 3" src="https://img.shields.io/badge/SvelteKit-3-FF3E00?logo=svelte&logoColor=white" />
    <img alt="License CC BY-NC 4.0" src="https://img.shields.io/badge/License-CC_BY--NC_4.0-6f42c1" />
    <img alt="Image GHCR" src="https://img.shields.io/badge/GHCR-gpt--image--linux-1f6f8b?logo=github&logoColor=white" />
  </p>
</div>

<a id="english"></a>

## Overview

GPT Image Panel is a web UI for image generation, editing, and gallery management, backed by your own server. It connects to an external GPT-compatible image API and keeps images plus metadata in local SQLite.

This project is only a control panel. It does not provide, proxy, resell, or modify any upstream model service. Generation capability, billing, account permissions, and content policy all come from the provider you configure.

## Features

- **Generation** via `/v1/images/generations`, `/v1/responses`, or OpenAI-compatible `/v1/chat/completions`. **GPT Image 2.6** (`flare`/`sunburst`) adds complexity control, vector SVG, animated GIF, and markup-guided edits; `gpt-image-2` remains the default.
- **Editing** via `/v1/images/edits` with a browser mask editor (brush/shape/lasso, feathering, gap-fill) and markup editor. Masked results paste back onto the untouched original with a color-drift guard.
- **AI Assistant & Agent mode**: prompt rewrite/check/variants, parameter recommendations, job diagnosis, and multi-turn agent chat that plans and creates images through the job queue — batches, dependent rounds, and `@` references to earlier images, with server-side history and resumable streaming. Requires a function-calling model.
- **Job queue** on SQLite with SSE progress, cancellation, retry, persisted history, and shared concurrency limits. Opt-in streaming previews (1–10 images) show token usage and estimated USD cost when the upstream reports `usage`.
- **API presets** with base URL/path/key, health checks, SOCKS5 proxy, webhook, env-ref secrets, and capability flags (`supports_mask`, `prompt_guard`); presets export/import as JSON and share via link, never containing the key.
- **Reference asset packs**: ordered gallery collections reusable as multi-image edit sources or `@alias` references in Agent chat.
- **Gallery** with cursor pagination, search/filter, favorites, collections, lightbox, batch actions, ZIP import/export, and thumbnails; optional Cloudflare R2 backup sync (local SQLite and images stay the source of truth).
- **Security**: access-key gate, IP/Host allowlists, trusted proxy headers, CSRF checks, CSP nonce injection, and optional JSON/Prometheus metrics.

## Quick Start

### One-click deploy prompt

Paste the prompt below to an AI agent (e.g. Claude Code, Codex CLI) and it will deploy GPT Image Panel with Docker on a Linux server:

```text
Help me deploy GPT Image Panel on this Linux server using Docker.

1. Check that Docker Engine and the Compose plugin are installed; install and start them if missing.
2. Clone the repo and enter it: git clone https://github.com/Z1rconium/gpt-image-panel.git && cd gpt-image-panel
3. Prepare the storage directories: sudo mkdir -p images data/logs && sudo chown -R 1001:1001 images data
4. Create .env from .env.example and set a strong random ACCESS_KEY; keep it secret and never commit it.
5. Run docker-compose up -d --force-recreate, then verify http://127.0.0.1:9090/health returns 200.
6. Report the access URL (compose binds to loopback — explain how to expose it externally, e.g. via a reverse proxy), and remind me to change the key after first login.

If any step fails, show the error, explain the cause, fix it, and retry before moving on.
```

### Prepare storage directories

On Linux with Docker's default UID/GID mapping, the container writes to its bind mounts as `1001:1001`. From the project directory on the host, run:

```bash
sudo mkdir -p images data/logs
sudo chown -R 1001:1001 images data
```

### Docker Compose

```bash
cp .env.example .env
# edit .env: set ACCESS_KEY and your upstream API credentials
docker-compose up -d --force-recreate
```

Open `http://127.0.0.1:9090`. Compose binds to loopback and serves plain HTTP, so disable Secure cookies for local use:

```bash
ACCESS_COOKIE_SECURE=false ACCESS_KEY_COOKIE_NAME=gpt_image_access docker-compose up -d --force-recreate
```

Keep `ACCESS_COOKIE_SECURE=true` when serving over HTTPS. To skip the access gate for local testing, leave `ACCESS_KEY` empty and set `ALLOW_UNAUTHENTICATED=true`.

> **Single-workspace trust model:** `ACCESS_KEY` unlocks one shared workspace; it does not create per-user accounts or isolate conversations, gallery images, settings, or spending. Never share the key with untrusted people, and do not expose the instance to a public or multi-user audience. Use `ALLOW_UNAUTHENTICATED=true` only on a trusted loopback/local test instance.

### Docker

```bash
docker build -t gpt-image-panel .
docker run -d --name gpt-image-panel \
  -p 127.0.0.1:9090:9090 \
  -e ACCESS_KEY=change-me \
  -e ACCESS_COOKIE_SECURE=false \
  -e ACCESS_KEY_COOKIE_NAME=gpt_image_access \
  -v $(pwd)/images:/app/images \
  -v $(pwd)/data:/app/data \
  gpt-image-panel
```

The multi-stage image compiles the frontend bundle and a CGO-enabled Go binary with libvips and SQLite FTS5. The runtime is Alpine (musl) with only the loaders this service can reach: `vips-heif` (HEIC/HEIF/AVIF), `vips-magick` plus ImageMagick's coder modules (BMP/ICO) and librsvg (SVG). Release images are built and pushed from a workstation, not from CI: `deploy/docker-release.sh --push --promote-latest` builds `linux/amd64` and `linux/arm64` on the persistent builder from `deploy/buildx-builder.sh` and pushes `${IMAGE}:${TAG}` (`TAG` from `VERSION`) plus `:latest`; `--local` loads a single-arch image for the host architecture into the local daemon instead (`--platforms` overrides it; `--local-arm64` stays explicit). Every stage executes on the build machine: the Go stage cross-compiles a differing target architecture through the Zig C toolchain (`zig cc -target <arch>-linux-musl`) against target-arch libvips headers/libs installed into an `apk --arch` sysroot, and the runtime rootfs is likewise assembled by native `apk --arch` plus `fc-cache --sysroot` (the final stage is FROM + COPY only), so an arm64 build from an amd64 host (or the other way around) runs no build step under QEMU at all. A native arm64 node (`REMOTE_ENDPOINT=ssh://… deploy/buildx-builder.sh`) is therefore optional, not a requirement for speed. If Docker Hub or the Alpine CDN is slow, override the base images and mirror:

```bash
docker build \
  --build-arg GO_BASE_IMAGE=docker.m.daocloud.io/library/golang:1.24-alpine \
  --build-arg RUNTIME_BASE_IMAGE=docker.m.daocloud.io/library/alpine:3.23 \
  --build-arg NODE_BASE_IMAGE=docker.m.daocloud.io/library/node:24-alpine \
  --build-arg APK_MIRROR=mirrors.tuna.tsinghua.edu.cn \
  --build-arg ZIG_MIRROR=https://pkg.machengine.org/zig \
  -t gpt-image-panel .
```

### Reverse Proxy (Caddy)

```caddyfile
panel.example.com {
    reverse_proxy 127.0.0.1:9090
}
```

For HTTPS, set the matching origin and Host allowlist:

```dotenv
PUBLIC_ORIGIN=https://panel.example.com
ALLOWED_HOSTS=panel.example.com
ACCESS_COOKIE_SECURE=true
```

Automatic HTTPS requires the hostname to resolve to this server with ports `80`/`443` reachable; behind a CDN, its edge certificate must cover the full hostname. If Caddy runs in a container, `127.0.0.1` refers to that container — use the app service name instead.

### Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| `mkdir images/thumbs: permission denied` | The container cannot write to the host bind mounts. [Prepare the storage directories](#prepare-storage-directories), then start the container again. |
| `400 Bad Request: Host is not allowed` | `Host` header doesn't match `ALLOWED_HOSTS` / `PUBLIC_ORIGIN`. Fix the typo, then `docker-compose up -d --force-recreate`. |
| Login loop over plain HTTP | `ACCESS_COOKIE_SECURE=true` blocks cookies on HTTP. Set it to `false` (with the cookie name override) for direct HTTP testing. |
| Saving a preset fails | Use a secret reference bound to the same purpose and origin, or enable plaintext secrets where appropriate. |

## Configuration

All environment variables and defaults are documented in **[CONFIGURATION.md](CONFIGURATION.md)**; `.env.example` lists the common ones.

Settings resolve in three layers: **environment variables** (read once at process start), **Overall Config** (overrides persisted in SQLite via `/api/settings/overall-config`; hot-reloadable keys apply immediately), and **Web Settings** (API presets, prompt optimizer, AI Assistant, R2, NodeImage — once saved, the matching env var no longer applies). Compose forwards only the variables listed in `docker-compose.yml`.

| Variable | Purpose |
| --- | --- |
| `ACCESS_KEY` / `ALLOW_UNAUTHENTICATED` / `TURNSTILE_*` | Access gate (required unless unauthenticated is allowed); optional Cloudflare Turnstile. |
| `DEFAULT_API_URL` / `DEFAULT_API_KEY` / `DEFAULT_API_PATH` | Default upstream preset. Prefer env refs such as `${OPENAI_API_KEY}`. |
| `PUBLIC_ORIGIN` / `ALLOWED_HOSTS` | Reverse-proxy Host/CSRF hardening; must match the deployed domain. |
| `MAX_ACTIVE_GENERATE_JOBS` / `MAX_QUEUED_GENERATE_JOBS` | Running image-unit limit and queue capacity (new jobs return `429` beyond it). |
| `IMAGES_DIR` / `DATA_DIR` / `DATABASE_FILE` / `LOG_LEVEL` | Storage paths and logging. |
| `AI_ASSISTANT_*` / `PROMPT_OPTIMIZER_*` | Assistant and optimizer endpoints; Assistant is on by default. |
| `R2_*` / `NODEIMAGE_API_KEY` | Optional gallery backup and NodeImage uploads. |
| `SECRET_REGISTRY_JSON` | Declares `${ENV_VAR}` references with purpose and origin bindings. |
| `ENABLE_METRICS` | Enables JSON/Prometheus metrics. |

With `ENABLE_METRICS=true`, `/api/metrics` exposes SQLite coordination and image-unit lease diagnostics (`lease_lost` should stay at zero).

## Usage

1. Open the panel and unlock with `ACCESS_KEY`. The header button switches between English and Simplified Chinese.
2. In **Settings**, create or select an API preset (base URL, path, model, response format, API key or env ref). Optionally configure SOCKS5 proxy, webhook, prompt optimizer, AI Assistant, R2 backup, or NodeImage upload, then save and run the health check.
3. Generate from a prompt, or upload/select source images and run edits.
4. Use **Gallery** for reuse, filtering, favorites, batch actions, import/export, and R2 sync.

**Presets**: `/?apiUrl=https://api.example.com&apiModel=gpt-image-2` offers to create a preset with that URL and model — nothing is saved until you confirm, only `https` is accepted, and the parameters are stripped from the address bar (`?model=` is the gallery filter, hence `apiModel`). **Export** downloads a versioned JSON package that never contains the key, **Share link** copies a `?preset=` link, and **Import** previews a file, clipboard JSON, or shared link before applying.

**Agent mode**: enable it in Settings → AI Assistant with a function-calling model, then switch to **Agent** in the header. Reference earlier images with `@round-1-image-1`, attach gallery images, and press Ctrl/Cmd+Enter; Stop cancels a running reply. **Send as new branch** and **Regenerate** create siblings of a historical turn, and **Conversation path** restores any path after reload — only ancestors on the executing path enter model history, and switching paths stops no work. Web search is off by default and requires a `/v1/responses` endpoint that supports it; incompatible configurations block submission instead of silently retrying without search. Web search and image generation/editing are mutually exclusive: enabling search disables image tools for that turn, and explicitly requesting both is rejected with HTTP 422. The dropdown beside each model field in Settings lists the models of the current endpoint — it loads on first open, and the refresh button shows a model a relay just added; typing or pasting an ID outside the list still works and saves as before. **Model for this turn** in the composer overrides the saved Agent model for the next message and its tool rounds only: it resets on the following message, when you switch conversation or path, and whenever the assistant connection changes. When the list is unavailable the composer says so and keeps sending with the saved model.

### GPT Image 2.6

`gpt-image-2.6-flare` suits fast iteration; `gpt-image-2.6-sunburst` suits detailed compositions and precise edits. Both support `auto/low/medium/high/xhigh/max` quality, with **Complexity** controlling planning separately from quality.

- **Markup edits**: draw in the browser or upload a transparent PNG layer. The overlay is sent separately as `markup`, never flattened onto the original. Markup and masks are mutually exclusive, and markup edits do not use paste-back.
- **SVG**: a single vector result — preview/download keep the vector, the gallery uses a raster thumbnail. **GIF**: 2–64 frames at 20–2000 ms each (default 9 × 200 ms). Both are generation-only: no reference inputs, masks, markup, or streaming previews.
- Built-in 2.6 rates: $5/M text input, $8/M image input, $30/M image output tokens, overridable with `IMAGE_COST_RATES_JSON`.

The Docker image bundles the libvips/librsvg runtime; local development needs their dev packages (e.g. `apt-get install libvips-dev`), and SVG rasterization runs in a sandboxed subprocess.

### Mask editing and paste-back

The Edit workflow includes a mask editor (brush/eraser/shape/lasso, feathering, magnetic snapping) or accepts an imported PNG mask; saved masks persist to `MASKS_DIR` and are restored on retry after the source image is re-verified. By default (`MASK_PASTE_BACK_DEFAULT=true`), only masked pixels come from the model and everything else reverts to the untouched original with a feathered boundary; a color-drift guard skips paste-back if the model altered pixels outside the mask. Turn it off per edit, or set `supports_mask=false` in a preset for upstreams that reject mask uploads.

### Supported upstream paths

| Path | Notes |
| --- | --- |
| `/v1/images/generations` | Standard generation; reads image data from `data[]`. |
| `/v1/responses` | Reads base64 images from `image_generation_call` output items. |
| `/v1/chat/completions` | Extracts image URLs/base64 from messages or SSE chunks. |
| `/v1/images/edits` | Multipart source images and supported edit params. |

For `/v1/responses` and `/v1/chat/completions`, size/quality/format/compression/quantity/background controls are disabled because those paths don't share the same parameter contract.

### Custom async providers

Gateways that accept a task and finish later can use a declarative JSON mapping instead of the OpenAI paths: choose **Custom async provider** in Settings and paste the mapping. The flow is submit → poll until a terminal status → read images; paths support only `$.a.b[0]` and `[*]`, nothing is evaluated as code. v2 mappings add task-id polling (`poll.task_id_path` + `poll.url_template`) and `"mode": "sync"` for providers whose submit response already contains images. Status/result/cancel URLs must be same-origin and pass SSRF checks, and images download without credentials. Interrupted units resume polling from the persisted task id instead of resubmitting, and failed units keep a redacted record under **Job History → Diagnostics**.

### Streaming preview and cost

Streaming preview is opt-in for Images generation/edit and `/v1/responses` (1–10 images, 1–3 intermediate frames); each image is a separate queue unit under the concurrency limit. If the upstream rejects `stream`/`partial_images`, the job fails with a clear error instead of silently retrying non-streaming, which could double-bill. Partial frames live only in server memory and are gone after a restart. **Estimated cost is not a bill** — it is computed only from the `usage` the upstream returns; when usage or a model price is missing, the UI explains why instead of showing `$0.00`.

### Gallery and notifications

- Drag-select on desktop or Ctrl/⌘/Shift; on touch screens a horizontal swipe toggles a card. The lightbox supports pinch/double-tap zoom and long-press for download/favorite/edit.
- ZIP exports include collection names, asset aliases, and member order; import restores them and suffixes conflicts (up to 10,000 images per import).
- **Workspace preferences → Notify when tasks finish** is off by default; notifications fire once per image task or Agent turn while the page is in the background. Use Webhooks for delivery after the page closes.
- Queued tasks freeze non-secret provider settings; changing the preset's API origin stops the queued task rather than sending updated credentials to the old origin.

## Development

### Project structure

```text
backend-go/
  cmd/gpt-image-panel/  # single binary: serve, migrate, healthcheck
  internal/             # api, config, core, integrations, runtime, schemas, services, store
backend/tests/          # black-box HTTP contract tests (pytest)
contracts/              # frozen v2 contract snapshots
frontend/               # SvelteKit app (src/lib, src/routes, tests)
deploy/                 # nginx.conf, multi-arch release scripts
Dockerfile  docker-compose.yml  .env.example
```

### Architecture

- **Backend**: Go single binary (`backend-go/cmd/gpt-image-panel`) handling HTTP/SSE, SQLite migrations, background dispatchers, libvips image processing, and static asset serving.
- **Frontend**: SvelteKit static app; the production backend serves `frontend/build/`.
- **Storage**: images in `images/` (thumbnails in `images/thumbs/`), SQLite in `data/app.sqlite3`, logs in `data/logs/`.
- **Coordination**: jobs, leases, SSE slots, and scheduler ownership use SQLite leases.
- **Stack**: Go 1.24, go-sqlite3 (`sqlite_fts5`), libvips, librsvg, AWS SDK v2 · SvelteKit 3, TypeScript, Tailwind CSS 4 · Playwright, pytest (black-box contract tests). Browser baseline: Chrome 111+, Safari 16.4+, Firefox 128+.

### Local development

```bash
cd backend-go
go test -tags sqlite_fts5 ./...
cd ..
npm --prefix frontend install
ALLOW_UNAUTHENTICATED=true npm run backend:dev
```

In another terminal:

```bash
npm run frontend:dev
```

Open `http://localhost:5173`; Vite proxies `/api` and `/health` to the Go backend at `127.0.0.1:9090`. For a production-style smoke test:

```bash
npm run frontend:build
cd backend-go && CGO_ENABLED=1 go build -tags sqlite_fts5 -o bin/gpt-image-panel ./cmd/gpt-image-panel && cd ..
ALLOW_UNAUTHENTICATED=true ./backend-go/bin/gpt-image-panel serve
```

### Testing

```bash
cd backend-go && go vet -tags "sqlite_fts5 testhooks" ./... && go test -race -tags "sqlite_fts5 testhooks" ./... && cd ..
npm run frontend:check
npm --prefix frontend run test:unit
python -m pip install -r backend/requirements-contract.txt
npm run test:contract
npm run test:e2e
```

Go tests, `frontend:check`, `test:unit`, and the black-box HTTP contract suite run against the compiled Go binary (`gpt-image-panel-testhooks`). Bundle and worker checks inspect the production build, so run `npm run frontend:build` first (`check:bundle`, `check:worker-build`). The opt-in frontend performance suite is `npm run test:e2e:perf`. If Playwright browsers are missing: `npm --prefix frontend exec playwright install chromium`.

### Contributor boundaries

- Keep browser calls same-origin through `/api/*`, and keep ownership boundaries under `backend-go/internal/`: routers in `api/routers/`, DTOs/validators in `schemas/`, persistence in `store/`, upstream/cloud clients in `integrations/`, orchestration in `services/`, mirrored frontend types in `frontend/src/lib/api/types/`.
- Keep public contracts stable unless a breaking change is intentional: paths, methods, status codes, cookies, SSE event names, response shapes, and queue lifecycle (`contracts/` holds frozen v2 snapshots).
- Keep validation centralized: image byte validation, safe paths, SSRF-sensitive URL handling, and secret masking.
- When adding an environment variable, update `backend-go/internal/config/`, `CONFIGURATION.md`, `.env.example`, and `docker-compose.yml` when configurable in Compose.
- Never commit runtime artifacts: `images/`, `data/`, `backend-go/bin/`, `frontend/build/`, `.svelte-kit/`, Playwright reports, databases, or logs.

## Roadmap

The Python-to-Go backend migration is complete: since **`v3.0.0-beta.1`** the production runtime is a single Go binary. The current SQLite schema is version 44; back up `./data` before rollback because newer schemas are not compatible with `v2.0.1`. Per-release details are in the [changelog](CHANGELOG.md).

## License

Licensed under [CC BY-NC 4.0](./LICENSE) (Creative Commons Attribution-NonCommercial 4.0 International).
