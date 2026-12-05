#!/usr/bin/env sh
# Create or re-create the persistent buildx builder used for GHCR releases.
# See AGENTS.md ("Multi-Architecture GHCR Release").
#
#   deploy/buildx-builder.sh                                    # local node only
#   REMOTE_ENDPOINT=ssh://user@arm64-host deploy/buildx-builder.sh   # + native node
#
# The local node is created with deploy/buildkitd.toml (raised cache-mount GC
# limits). When REMOTE_ENDPOINT is set, each node is pinned to its native
# platform so `docker buildx bake release` builds both platforms natively;
# when omitted, the local node keeps full host+QEMU multi-platform support. The
# Alpine (musl) runtime has no cross C toolchain, so the Go stage compiles on
# the target platform: publishing arm64 from an amd64-only builder emulates the
# whole CGO build, which is several times slower than a native arm64 node.
set -eu

BUILDER=${BUILDER:-gpt-image-linux-builder}
REMOTE_ENDPOINT=${REMOTE_ENDPOINT:-}
here=$(cd "$(dirname "$0")" && pwd)
config="$here/buildkitd.toml"
flags='--allow-insecure-entitlement=network.host'

if docker info >/dev/null 2>&1; then
  run_docker() { docker "$@"; }
elif command -v sudo >/dev/null 2>&1 && sudo -n docker info >/dev/null 2>&1; then
  run_docker() { sudo docker "$@"; }
else
  echo "Cannot access Docker daemon. Add your user to the docker group (newgrp docker) or configure passwordless sudo." >&2
  exit 1
fi

host_arch=$(run_docker info --format '{{.Architecture}}')
case "$host_arch" in
  x86_64 | amd64) local_platform=linux/amd64; other_platform=linux/arm64 ;;
  aarch64 | arm64) local_platform=linux/arm64; other_platform=linux/amd64 ;;
  *) echo "unsupported host architecture: $host_arch" >&2; exit 1 ;;
esac
REMOTE_PLATFORM=${REMOTE_PLATFORM:-$other_platform}

if run_docker buildx inspect "$BUILDER" >/dev/null 2>&1; then
  echo "Re-creating builder $BUILDER (BuildKit state volumes are kept)"
  run_docker buildx rm --keep-state "$BUILDER"
fi

if [ -n "$REMOTE_ENDPOINT" ]; then
  run_docker buildx create --name "$BUILDER" --driver docker-container \
    --platform "$local_platform" \
    --buildkitd-config "$config" --buildkitd-flags "$flags"
  run_docker buildx create --append --name "$BUILDER" --node "${BUILDER}-remote" \
    --driver docker-container --platform "$REMOTE_PLATFORM" \
    --buildkitd-config "$config" --buildkitd-flags "$flags" \
    "$REMOTE_ENDPOINT"
else
  run_docker buildx create --name "$BUILDER" --driver docker-container \
    --buildkitd-config "$config" --buildkitd-flags "$flags"
fi

run_docker buildx inspect --bootstrap "$BUILDER"
