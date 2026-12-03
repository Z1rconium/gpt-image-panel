# syntax=docker/dockerfile:1
# Base images are pinned to multi-arch index digests so amd64 and arm64 always
# build from consistent upstream revisions. Override via --build-arg if needed.
ARG NODE_BASE_IMAGE=node:24-alpine@sha256:6a1c190e17215d844926b0677f4bf87273ff7d5e54db06d3b5b5863ab0b09a3d
ARG GO_BASE_IMAGE=golang:1.24-bookworm@sha256:1a6d4452c65dea36aac2e2d606b01b4a029ec90cc1ae53890540ce6173ea77ac
ARG RUNTIME_BASE_IMAGE=debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

FROM --platform=$BUILDPLATFORM ${NODE_BASE_IMAGE} AS frontend-builder
WORKDIR /frontend
COPY frontend/package*.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund
COPY frontend/vite.config.ts frontend/tsconfig.json ./
COPY frontend/static/ ./static/
COPY frontend/src/ ./src/
RUN --mount=type=cache,target=/frontend/node_modules/.vite \
    ./node_modules/.bin/svelte-kit sync && npm run build
COPY frontend/scripts/precompress.mjs ./scripts/precompress.mjs
RUN UV_THREADPOOL_SIZE="$(node -p 'require("node:os").availableParallelism()')" npm run precompress

FROM --platform=$BUILDPLATFORM ${GO_BASE_IMAGE} AS go-modules
ARG GOPROXY=""
WORKDIR /src/backend-go
COPY backend-go/go.mod backend-go/go.sum ./
RUN --mount=type=cache,id=go-mod,target=/go/pkg/mod \
    if [ -n "${GOPROXY}" ]; then export GOPROXY="${GOPROXY}"; fi && \
    go mod download

FROM go-modules AS python-shim
ARG TARGETOS
ARG TARGETARCH
COPY backend-go/cmd/python-healthcheck-shim/ ./cmd/python-healthcheck-shim/
RUN --mount=type=cache,id=go-build-${TARGETARCH},target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -trimpath -ldflags="-s -w" -o /out/python ./cmd/python-healthcheck-shim

FROM --platform=$BUILDPLATFORM ${GO_BASE_IMAGE} AS go-builder
ARG TARGETOS
ARG TARGETARCH
ARG BUILDARCH
ARG GO_PGO=auto
ARG EMBED_FRONTEND=true
ARG APT_MIRROR=""
ARG GOPROXY=""
ARG DEBIAN_FRONTEND=noninteractive
WORKDIR /src/backend-go

RUN rm -f /etc/apt/apt.conf.d/docker-clean && \
    printf 'Binary::apt::APT::Keep-Downloaded-Packages "true";\n' > /etc/apt/apt.conf.d/keep-cache && \
    if [ -n "${APT_MIRROR}" ]; then \
      for f in /etc/apt/sources.list /etc/apt/sources.list.d/debian.sources; do \
        [ -f "$f" ] && sed -i -E "s#https?://(deb|security)\\.debian\\.org#http://${APT_MIRROR}#g" "$f"; \
      done; \
    fi

# Package files land in a disposable build layer, so avoid per-file fsync on unpack.
RUN --mount=type=cache,id=apt-cache-builder-${BUILDARCH}-${TARGETARCH},target=/var/cache/apt,sharing=locked \
    --mount=type=cache,id=apt-lists-builder-${BUILDARCH}-${TARGETARCH},target=/var/lib/apt/lists,sharing=locked \
    case "${BUILDARCH}:${TARGETARCH}" in \
      amd64:amd64|arm64:arm64) \
        apt-get update && \
        apt-get install -y --no-install-recommends -o Dpkg::Options::=--force-unsafe-io libvips-dev pkg-config ;; \
      amd64:arm64) \
        dpkg --add-architecture arm64 && \
        apt-get update && \
        apt-get install -y --no-install-recommends -o Dpkg::Options::=--force-unsafe-io crossbuild-essential-arm64 libvips-dev:arm64 pkg-config ;; \
      arm64:amd64) \
        dpkg --add-architecture amd64 && \
        apt-get update && \
        apt-get install -y --no-install-recommends -o Dpkg::Options::=--force-unsafe-io crossbuild-essential-amd64 libvips-dev:amd64 pkg-config ;; \
      *) \
        echo "Unsupported cross-compile pair ${BUILDARCH} -> ${TARGETARCH}" >&2; \
        exit 1 ;; \
    esac

COPY --from=go-modules /src/backend-go/go.mod /src/backend-go/go.sum ./
COPY backend-go/ ./
COPY --from=frontend-builder /frontend/build ./internal/api/frontendembed/dist
RUN --mount=type=cache,id=go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=go-build-${TARGETARCH},target=/root/.cache/go-build \
    if [ -n "${GOPROXY}" ]; then export GOPROXY="${GOPROXY}"; fi && \
    if [ "${TARGETARCH}" != "${BUILDARCH}" ]; then \
      case "${TARGETARCH}" in \
        arm64) \
          export CC="aarch64-linux-gnu-gcc"; \
          export PKG_CONFIG_LIBDIR="/usr/lib/aarch64-linux-gnu/pkgconfig:/usr/share/pkgconfig" ;; \
        amd64) \
          export CC="x86_64-linux-gnu-gcc"; \
          export PKG_CONFIG_LIBDIR="/usr/lib/x86_64-linux-gnu/pkgconfig:/usr/share/pkgconfig" ;; \
        *) \
          echo "Unsupported cross-compile target ${TARGETARCH}" >&2; \
          exit 1 ;; \
      esac; \
    fi && \
    TAGS="sqlite_fts5" && \
    if [ "${EMBED_FRONTEND}" = "true" ]; then TAGS="${TAGS} embed_frontend"; fi && \
    CGO_ENABLED=1 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -tags "${TAGS}" -pgo="${GO_PGO}" -trimpath -ldflags="-s -w" -o /out/gpt-image-panel ./cmd/gpt-image-panel

FROM ${RUNTIME_BASE_IMAGE} AS runtime
ARG TARGETARCH
ARG APT_MIRROR=""
ARG DEBIAN_FRONTEND=noninteractive
RUN rm -f /etc/apt/apt.conf.d/docker-clean && \
    printf 'Binary::apt::APT::Keep-Downloaded-Packages "true";\n' > /etc/apt/apt.conf.d/keep-cache && \
    if [ -n "${APT_MIRROR}" ]; then \
      for f in /etc/apt/sources.list /etc/apt/sources.list.d/debian.sources; do \
        [ -f "$f" ] && sed -i -E "s#https?://(deb|security)\\.debian\\.org#http://${APT_MIRROR}#g" "$f"; \
      done; \
    fi

# ImageMagick pulls in desktop data that this headless service never reads: the
# shared MIME database and X11 client data. Both are installed in this same
# layer, so removing them here actually shrinks the image.
RUN --mount=type=cache,id=apt-cache-runtime-${TARGETARCH},target=/var/cache/apt,sharing=locked \
    --mount=type=cache,id=apt-lists-runtime-${TARGETARCH},target=/var/lib/apt/lists,sharing=locked \
    apt-get update && \
    apt-get install -y --no-install-recommends -o Dpkg::Options::=--force-unsafe-io ca-certificates fonts-dejavu-core libvips42 librsvg2-2 && \
    rm -rf /usr/share/doc/* /usr/share/man/* /usr/share/mime /usr/share/X11

RUN groupadd -g 1001 appgroup && \
    useradd -u 1001 -g appgroup -s /bin/bash -m appuser

WORKDIR /app
RUN mkdir images data && \
    chown -R appuser:appgroup images data
COPY --from=go-builder --chown=appuser:appgroup /out/gpt-image-panel /usr/local/bin/gpt-image-panel
COPY --from=python-shim --chown=appuser:appgroup /out/python /usr/local/bin/python
COPY --from=frontend-builder --chown=appuser:appgroup /frontend/build ./frontend/build/
COPY --chown=appuser:appgroup VERSION .

EXPOSE 9090

ENV GRANIAN_HOST=0.0.0.0 \
    GRANIAN_PORT=9090

HEALTHCHECK --interval=30s --timeout=10s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/gpt-image-panel", "healthcheck"]

# Declared last so a changing version/revision only touches image metadata and
# never invalidates the filesystem layers above.
ARG APP_VERSION=dev
ARG VCS_REF=unknown
LABEL org.opencontainers.image.source="https://github.com/Z1rconium/gpt-image-linux" \
      org.opencontainers.image.version="${APP_VERSION}" \
      org.opencontainers.image.revision="${VCS_REF}"

USER appuser

CMD ["/usr/local/bin/gpt-image-panel", "serve"]
