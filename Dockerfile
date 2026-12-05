# syntax=docker/dockerfile:1
# Base images are pinned to multi-arch index digests so amd64 and arm64 always
# build from consistent upstream revisions. Override via --build-arg if needed.
#
# Runtime family is Alpine (musl). Debian's libvips42 hard-depends on ~150MB of
# loaders this service never calls (poppler, openexr, hdf5, cfitsio, matio,
# openslide, gsf), while Alpine splits the codecs into opt-in subpackages, so
# the runtime carries only what `media.ImageFileExtensions` can actually be:
# vips-heif (HEIC/HEIF/AVIF), vips-magick (BMP/ICO), librsvg (SVG).
ARG NODE_BASE_IMAGE=node:24-alpine@sha256:6a1c190e17215d844926b0677f4bf87273ff7d5e54db06d3b5b5863ab0b09a3d
ARG GO_BASE_IMAGE=golang:1.24-alpine@sha256:8bee1901f1e530bfb4a7850aa7a479d17ae3a18beb6e09064ed54cfd245b7191
ARG RUNTIME_BASE_IMAGE=alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2

FROM --platform=$BUILDPLATFORM ${NODE_BASE_IMAGE} AS frontend-builder
WORKDIR /frontend
COPY frontend/package*.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund --prefer-offline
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

# No --platform pin: musl has no Debian-style cross toolchain here, so the CGO
# build runs on the target platform. Native builds stay native; an arm64 target
# on an amd64 host is emulated, which is why multi-arch releases should attach a
# native arm64 node (REMOTE_ENDPOINT in deploy/buildx-builder.sh) instead.
FROM ${GO_BASE_IMAGE} AS go-builder
ARG TARGETOS
ARG TARGETARCH
ARG GO_PGO=auto
ARG EMBED_FRONTEND=true
ARG APK_MIRROR=""
ARG GOPROXY=""
WORKDIR /src/backend-go

RUN if [ -n "${APK_MIRROR}" ]; then \
      sed -i -E "s#https?://dl-cdn\.alpinelinux\.org#http://${APK_MIRROR}#g" /etc/apk/repositories; \
    fi

# build-base + the three -dev packages mirror the `#cgo pkg-config: vips libpng
# libjpeg libwebp` directive in internal/core/imaging.
RUN --mount=type=cache,id=apk-cache-builder-${TARGETARCH},target=/var/cache/apk \
    apk add build-base vips-dev libpng-dev libjpeg-turbo-dev libwebp-dev pkgconf

COPY --from=go-modules /src/backend-go/go.mod /src/backend-go/go.sum ./
COPY backend-go/ ./
COPY --from=frontend-builder /frontend/build ./internal/api/frontendembed/dist
RUN --mount=type=cache,id=go-mod,target=/go/pkg/mod \
    --mount=type=cache,id=go-build-${TARGETARCH},target=/root/.cache/go-build \
    if [ -n "${GOPROXY}" ]; then export GOPROXY="${GOPROXY}"; fi && \
    TAGS="sqlite_fts5" && \
    if [ "${EMBED_FRONTEND}" = "true" ]; then TAGS="${TAGS} embed_frontend"; fi && \
    CGO_ENABLED=1 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -tags "${TAGS}" -pgo="${GO_PGO}" -trimpath -ldflags="-s -w" -o /out/gpt-image-panel ./cmd/gpt-image-panel

FROM ${RUNTIME_BASE_IMAGE} AS runtime
ARG TARGETARCH
ARG APK_MIRROR=""
RUN if [ -n "${APK_MIRROR}" ]; then \
      sed -i -E "s#https?://dl-cdn\.alpinelinux\.org#http://${APK_MIRROR}#g" /etc/apk/repositories; \
    fi

# vips-magick only gives vips the magickloader; the BMP/ICO decoders themselves
# live in ImageMagick's coder modules, which is why the `imagemagick` package is
# installed alongside it. That package also drags in desktop data this headless
# service never reads, and it lands in this same layer, so removing it here
# shrinks the image. fc-cache keeps SVG/markup text rendering off the slow path.
RUN --mount=type=cache,id=apk-cache-runtime-${TARGETARCH},sharing=locked,target=/var/cache/apk \
    apk add ca-certificates font-dejavu imagemagick librsvg tzdata vips vips-heif vips-magick && \
    fc-cache -f && \
    rm -rf /usr/share/mime /usr/share/doc /usr/share/man

RUN addgroup -g 1001 appgroup && \
    adduser -u 1001 -G appgroup -s /sbin/nologin -D -h /home/appuser appuser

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
