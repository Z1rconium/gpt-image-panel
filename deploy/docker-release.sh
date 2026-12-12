#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

MODE="local"
TAG="${TAG:-$(tr -d '\r\n' < VERSION)}"
VCS_REF="${VCS_REF:-$(git rev-parse HEAD)}"
BUILDER="${BUILDER:-gpt-image-linux-builder}"
PLATFORMS="${PLATFORMS:-}"
APK_MIRROR="${APK_MIRROR:-${APT_MIRROR:-}}"
GOPROXY="${GOPROXY:-}"
ZIG_VERSION="${ZIG_VERSION:-0.14.1}"
ZIG_MIRROR="${ZIG_MIRROR:-}"
GO_PGO="${GO_PGO:-auto}"
EMBED_FRONTEND="${EMBED_FRONTEND:-true}"
LOCAL_COMPRESSION="${LOCAL_COMPRESSION:-auto}"
EXPORT_CACHE="${EXPORT_CACHE:-true}"
IMAGE="${IMAGE:-ghcr.io/z1rconium/gpt-image-linux}"
PREFLIGHT=false
REFRESH_PGO=false
PROMOTE_LATEST=false
SMOKE_TEST=true
DRY_RUN=false

usage() {
  cat <<'EOF'
Usage: deploy/docker-release.sh [MODE] [OPTIONS]

Modes (mutually exclusive, last wins; default: --local):
  --local               Build an image for the host platform into the local daemon (--load)
  --local-arm64         Cross-compile linux/arm64 image into local Docker daemon (--load)
  --local-all           Build and load both linux/amd64 and linux/arm64 concurrently
  --push                Build multi-arch image and push to GHCR via release target
  --setup-only          Initialize/refresh persistent buildx builder and exit

Options:
  --tag <tag>           Image tag (default: VERSION file)
  --builder <name>      Buildx builder name (default: gpt-image-linux-builder)
  --platforms <csv>     Override bake target platforms (e.g. linux/amd64)
  --apk-mirror <host>   Alpine APK mirror host (e.g. mirrors.tuna.tsinghua.edu.cn)
  --go-proxy <url>      Go module proxy URL (e.g. https://goproxy.cn,direct)
  --zig-mirror <url>    Zig tarball mirror for cross CGO builds (flat layout,
                        e.g. https://pkg.machengine.org/zig; default ziglang.org)
  --pgo <auto|off>      Go PGO mode (default: auto)
  --embed-frontend <bool>
                        Embed precompressed frontend assets into Go binary (default: true)
  --no-cache-export     Set EXPORT_CACHE=false for bake release targets
  --preflight           Run gofmt check and go vet (-tags "sqlite_fts5 embed_frontend")
  --refresh-pgo         Regenerate backend-go/cmd/gpt-image-panel/default.pgo before build
  --promote-latest      Also tag :latest after --push (rejected for pre-release tags with '-')
  --no-smoke            Skip post-build container healthcheck smoke test
  --dry-run             Print resolved configuration and bake command without running
  -h, --help            Show this help message

Environment:
  LOCAL_COMPRESSION=auto|gzip|zstd
                        Local image compression (default: auto; uses zstd with containerd
                        image store, otherwise gzip)
  ZIG_VERSION=<ver>    Zig version for cross CGO builds (default: 0.14.1)
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --local) MODE="local"; shift ;;
    --local-arm64) MODE="local-arm64"; shift ;;
    --local-all) MODE="local-all"; shift ;;
    --push) MODE="push"; shift ;;
    --setup-only) MODE="setup-only"; shift ;;
    --tag) TAG="$2"; shift 2 ;;
    --builder) BUILDER="$2"; shift 2 ;;
    --platforms) PLATFORMS="$2"; shift 2 ;;
    --apk-mirror|--apt-mirror) APK_MIRROR="$2"; shift 2 ;;
    --go-proxy) GOPROXY="$2"; shift 2 ;;
    --zig-mirror) ZIG_MIRROR="$2"; shift 2 ;;
    --pgo) GO_PGO="$2"; shift 2 ;;
    --embed-frontend) EMBED_FRONTEND="$2"; shift 2 ;;
    --no-cache-export) EXPORT_CACHE="false"; shift ;;
    --preflight) PREFLIGHT=true; shift ;;
    --refresh-pgo) REFRESH_PGO=true; shift ;;
    --promote-latest) PROMOTE_LATEST=true; shift ;;
    --no-smoke) SMOKE_TEST=false; shift ;;
    --dry-run) DRY_RUN=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if [[ "$PROMOTE_LATEST" == "true" ]]; then
  if [[ "$MODE" != "push" ]]; then
    echo "Error: --promote-latest is only valid with --push." >&2
    exit 2
  fi
  if [[ "$TAG" == *-* ]]; then
    echo "Error: refusing --promote-latest for pre-release tag '$TAG' (contains '-')." >&2
    exit 2
  fi
fi

USE_SUDO=false
if docker info >/dev/null 2>&1; then
  USE_SUDO=false
elif command -v sudo >/dev/null 2>&1 && sudo -n docker info >/dev/null 2>&1; then
  USE_SUDO=true
else
  echo "Cannot access Docker daemon. Add user to the 'docker' group (newgrp docker) or configure passwordless sudo." >&2
  exit 1
fi

ACTIVE_DOCKER_CONFIG="${DOCKER_CONFIG:-}"
TMP_DOCKER_CONFIG=""
SMOKE_CID=""

# `--local` follows the host architecture so the post-build smoke test runs
# natively. Cross builds are just as fast (every stage executes on the build
# platform), so --local-arm64 stays opt-in for QEMU verification only.
host_arch() {
  local arch
  arch="$(run_docker info --format '{{.Architecture}}' 2>/dev/null || true)"
  case "$arch" in
    x86_64|amd64) echo "linux/amd64" ;;
    aarch64|arm64) echo "linux/arm64" ;;
    *) echo "" ;;
  esac
}

cleanup() {
  local rc=$?
  if [[ -n "$SMOKE_CID" ]]; then
    if [[ "$USE_SUDO" == "true" ]]; then
      if [[ -n "$ACTIVE_DOCKER_CONFIG" ]]; then
        sudo env "DOCKER_CONFIG=$ACTIVE_DOCKER_CONFIG" docker rm -f "$SMOKE_CID" >/dev/null 2>&1 || true
      else
        sudo docker rm -f "$SMOKE_CID" >/dev/null 2>&1 || true
      fi
    else
      DOCKER_CONFIG="${ACTIVE_DOCKER_CONFIG:-$HOME/.docker}" docker rm -f "$SMOKE_CID" >/dev/null 2>&1 || true
    fi
  fi
  if [[ -n "$TMP_DOCKER_CONFIG" && -d "$TMP_DOCKER_CONFIG" ]]; then
    if [[ "$USE_SUDO" == "true" ]]; then
      sudo rm -rf "$TMP_DOCKER_CONFIG" >/dev/null 2>&1 || true
    else
      rm -rf "$TMP_DOCKER_CONFIG" >/dev/null 2>&1 || true
    fi
  fi
  exit "$rc"
}
trap cleanup EXIT

run_docker() {
  if [[ "$USE_SUDO" == "true" ]]; then
    if [[ -n "$ACTIVE_DOCKER_CONFIG" ]]; then
      sudo env "DOCKER_CONFIG=$ACTIVE_DOCKER_CONFIG" docker "$@"
    else
      sudo docker "$@"
    fi
  else
    if [[ -n "$ACTIVE_DOCKER_CONFIG" ]]; then
      DOCKER_CONFIG="$ACTIVE_DOCKER_CONFIG" docker "$@"
    else
      docker "$@"
    fi
  fi
}

if [[ "$LOCAL_COMPRESSION" == "auto" ]]; then
  if run_docker info --format '{{.DriverStatus}}' 2>/dev/null | grep -q 'io.containerd.snapshotter.v1'; then
    LOCAL_COMPRESSION="zstd"
  else
    LOCAL_COMPRESSION="gzip"
  fi
fi
if [[ "$MODE" == local* && "$LOCAL_COMPRESSION" != "gzip" && "$LOCAL_COMPRESSION" != "zstd" ]]; then
  echo "Error: LOCAL_COMPRESSION must be auto, gzip, or zstd." >&2
  exit 2
fi

run_bake() {
  local env_vars=(
    "TAG=$TAG"
    "VCS_REF=$VCS_REF"
    "EXPORT_CACHE=$EXPORT_CACHE"
    "GO_PGO=$GO_PGO"
    "EMBED_FRONTEND=$EMBED_FRONTEND"
    "LOCAL_COMPRESSION=$LOCAL_COMPRESSION"
    "APK_MIRROR=$APK_MIRROR"
    "GOPROXY=$GOPROXY"
    "ZIG_VERSION=$ZIG_VERSION"
    "ZIG_MIRROR=$ZIG_MIRROR"
    "IMAGE=$IMAGE"
  )
  if [[ -n "$ACTIVE_DOCKER_CONFIG" ]]; then
    env_vars+=("DOCKER_CONFIG=$ACTIVE_DOCKER_CONFIG")
  fi
  if [[ "$USE_SUDO" == "true" ]]; then
    sudo env "${env_vars[@]}" docker buildx bake "$@"
  else
    env "${env_vars[@]}" docker buildx bake "$@"
  fi
}

has_ghcr_auth() {
  local cfg_dir
  if [[ -n "$ACTIVE_DOCKER_CONFIG" ]]; then
    cfg_dir="$ACTIVE_DOCKER_CONFIG"
  elif [[ "$USE_SUDO" == "true" ]]; then
    cfg_dir="/root/.docker"
  else
    cfg_dir="${HOME}/.docker"
  fi
  local cfg_file="$cfg_dir/config.json"
  if [[ "$USE_SUDO" == "true" ]]; then
    sudo test -f "$cfg_file" && sudo grep -q '"ghcr.io"' "$cfg_file"
  else
    test -f "$cfg_file" && grep -q '"ghcr.io"' "$cfg_file"
  fi
}

ensure_ghcr_login() {
  if has_ghcr_auth; then
    echo "Using existing ghcr.io registry credentials."
    return 0
  fi

  TMP_DOCKER_CONFIG="$(mktemp -d -t ghcr-docker-XXXXXX)"
  local src_buildx=""
  if [[ "$USE_SUDO" == "true" ]] && sudo test -d /root/.docker/buildx; then
    src_buildx="/root/.docker/buildx"
  elif [[ -d "${HOME}/.docker/buildx" ]]; then
    src_buildx="${HOME}/.docker/buildx"
  fi

  if [[ -n "$src_buildx" ]]; then
    if [[ "$USE_SUDO" == "true" ]]; then
      sudo cp -r "$src_buildx" "$TMP_DOCKER_CONFIG/buildx"
      sudo chmod -R 700 "$TMP_DOCKER_CONFIG"
    else
      cp -r "$src_buildx" "$TMP_DOCKER_CONFIG/buildx"
      chmod -R 700 "$TMP_DOCKER_CONFIG"
    fi
  fi

  ACTIVE_DOCKER_CONFIG="$TMP_DOCKER_CONFIG"
  echo "Logging into ghcr.io via git credential helper (temporary DOCKER_CONFIG)..."
  python3 - "$TMP_DOCKER_CONFIG" "$USE_SUDO" <<'PY'
import subprocess, sys

tmp_cfg, use_sudo = sys.argv[1], sys.argv[2] == "true"
p = subprocess.run(
    ["git", "credential", "fill"],
    input="protocol=https\nhost=github.com\n\n",
    text=True, capture_output=True, check=True,
)
creds = dict(line.split("=", 1) for line in p.stdout.splitlines() if "=" in line)
gh_user = creds.get("username", "")
gh_pass = creds.get("password", "")
if not gh_user or not gh_pass:
    raise SystemExit("Error: missing GitHub credentials from git credential fill")

cmd = (["sudo", "env"] if use_sudo else ["env"]) + [
    f"DOCKER_CONFIG={tmp_cfg}", "docker", "login", "ghcr.io", "-u", gh_user, "--password-stdin"
]
subprocess.run(cmd, input=gh_pass + "\n", text=True, check=True)
PY
}

ensure_builder() {
  local force="${1:-false}"
  if [[ "$force" == "true" ]] || ! run_docker buildx inspect "$BUILDER" >/dev/null 2>&1; then
    echo "Initializing buildx builder '$BUILDER' with deploy/buildkitd.toml..."
    if [[ -n "$ACTIVE_DOCKER_CONFIG" ]]; then
      BUILDER="$BUILDER" DOCKER_CONFIG="$ACTIVE_DOCKER_CONFIG" "$ROOT_DIR/deploy/buildx-builder.sh"
    else
      BUILDER="$BUILDER" "$ROOT_DIR/deploy/buildx-builder.sh"
    fi
  fi
}

smoke_test_image() {
  local image_ref="$1"
  local platform_arg="${2:-}"
  local run_args=(-d --rm -e "ALLOW_UNAUTHENTICATED=true")
  if [[ -n "$platform_arg" ]]; then
    run_args+=(--platform "$platform_arg")
  fi
  echo "Running healthcheck smoke test on ${image_ref}${platform_arg:+ ($platform_arg)}..."
  SMOKE_CID="$(run_docker run "${run_args[@]}" "$image_ref")"
  for attempt in $(seq 1 20); do
    if run_docker exec "$SMOKE_CID" /usr/local/bin/gpt-image-panel healthcheck >/dev/null 2>&1; then
      echo "Smoke test passed on attempt ${attempt}: ${image_ref}"
      run_docker rm -f "$SMOKE_CID" >/dev/null 2>&1 || true
      SMOKE_CID=""
      return 0
    fi
    sleep 1
  done
  echo "Container logs for failed smoke test (${image_ref}):" >&2
  run_docker logs "$SMOKE_CID" >&2 || true
  return 1
}

if [[ "$MODE" == "setup-only" ]]; then
  if [[ "$DRY_RUN" == "true" ]]; then
    echo "[dry-run] BUILDER=$BUILDER $ROOT_DIR/deploy/buildx-builder.sh"
    exit 0
  fi
  ensure_builder true
  exit 0
fi

case "$MODE" in
  local)
    BAKE_TARGET="local"
    IMAGE_REF="gpt-image-panel:${TAG}"
    EXTRA_BAKE_ARGS=(--load)
    if [[ -z "$PLATFORMS" ]]; then
      PLATFORMS="$(host_arch)"
      if [[ -z "$PLATFORMS" ]]; then
        echo "Error: cannot detect the host platform; pass --platforms." >&2
        exit 2
      fi
    fi
    SMOKE_PLATFORM="$PLATFORMS"
    ;;
  local-arm64)
    BAKE_TARGET="local-arm64"
    IMAGE_REF="gpt-image-panel:${TAG}-arm64"
    EXTRA_BAKE_ARGS=(--load)
    SMOKE_PLATFORM="${PLATFORMS:-linux/arm64}"
    ;;
  local-all)
    if [[ -n "$PLATFORMS" ]]; then
      echo "Error: --platforms cannot be combined with --local-all." >&2
      exit 2
    fi
    BAKE_TARGET="local-all"
    IMAGE_REF="gpt-image-panel:${TAG}, gpt-image-panel:${TAG}-arm64"
    EXTRA_BAKE_ARGS=(--load)
    SMOKE_PLATFORM=""
    ;;
  push)
    BAKE_TARGET="release"
    IMAGE_REF="${IMAGE}:${TAG}"
    EXTRA_BAKE_ARGS=(--push)
    SMOKE_PLATFORM=""
    ;;
esac

if [[ -n "$PLATFORMS" ]]; then
  EXTRA_BAKE_ARGS+=(--set "${BAKE_TARGET}.platform=${PLATFORMS}")
fi

if [[ "$DRY_RUN" == "true" ]]; then
  cat <<EOF
[dry-run]
  MODE=$MODE
  TAG=$TAG
  VCS_REF=$VCS_REF
  BUILDER=$BUILDER
  TARGET=$BAKE_TARGET
  IMAGE_REF=$IMAGE_REF
  PLATFORMS=${PLATFORMS:-<target default>}
  APK_MIRROR=${APK_MIRROR:-<default>}
  GOPROXY=${GOPROXY:-<default>}
  ZIG_VERSION=$ZIG_VERSION
  ZIG_MIRROR=${ZIG_MIRROR:-<default>}
  GO_PGO=$GO_PGO
  EMBED_FRONTEND=$EMBED_FRONTEND
  LOCAL_COMPRESSION=$LOCAL_COMPRESSION
  EXPORT_CACHE=$EXPORT_CACHE
  PREFLIGHT=$PREFLIGHT
  REFRESH_PGO=$REFRESH_PGO
  PROMOTE_LATEST=$PROMOTE_LATEST
  SMOKE_TEST=$SMOKE_TEST
  CMD: docker buildx bake --builder $BUILDER --progress=plain ${EXTRA_BAKE_ARGS[*]} $BAKE_TARGET
EOF
  exit 0
fi

if [[ "$REFRESH_PGO" == "true" ]]; then
  echo "Refreshing PGO profile via backend-go/scripts/collect-pgo.sh..."
  (cd "$ROOT_DIR/backend-go" && ./scripts/collect-pgo.sh)
fi

if [[ "$PREFLIGHT" == "true" ]]; then
  echo "Running Go preflight checks (gofmt + go vet)..."
  unformatted="$(gofmt -l backend-go)"
  if [[ -n "$unformatted" ]]; then
    echo "Unformatted Go files:" >&2
    echo "$unformatted" >&2
    exit 1
  fi
  (cd "$ROOT_DIR/backend-go" && go vet -tags "sqlite_fts5 embed_frontend" ./...)
fi

if [[ "$MODE" == "push" ]]; then
  ensure_ghcr_login
fi

ensure_builder false

echo "Building target '$BAKE_TARGET' (tag=$TAG, builder=$BUILDER)..."
run_bake --builder "$BUILDER" --progress=plain "${EXTRA_BAKE_ARGS[@]}" "$BAKE_TARGET"

if [[ "$MODE" == "push" ]]; then
  echo "Inspecting pushed manifest index for ${IMAGE_REF}..."
  run_docker buildx imagetools inspect "$IMAGE_REF"
  if [[ "$PROMOTE_LATEST" == "true" ]]; then
    echo "Promoting ${IMAGE}:latest -> ${IMAGE_REF}..."
    run_docker buildx imagetools create --tag "${IMAGE}:latest" "$IMAGE_REF"
    run_docker buildx imagetools inspect "${IMAGE}:latest"
  fi
  if [[ "$SMOKE_TEST" == "true" ]]; then
    run_docker pull "$IMAGE_REF"
  fi
fi

if [[ "$SMOKE_TEST" == "true" ]]; then
  if [[ "$MODE" == "local-all" ]]; then
    smoke_test_image "gpt-image-panel:${TAG}" "linux/amd64"
    smoke_test_image "gpt-image-panel:${TAG}-arm64" "linux/arm64"
  else
    smoke_test_image "$IMAGE_REF" "$SMOKE_PLATFORM"
  fi
fi
