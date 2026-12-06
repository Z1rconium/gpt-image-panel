#!/usr/bin/env sh
# Create or re-create the persistent buildx builder used for GHCR releases.
# See AGENTS.md ("Multi-Architecture GHCR Release").
#
#   deploy/buildx-builder.sh                                    # local node only
#   REMOTE_ENDPOINT=ssh://user@arm64-host deploy/buildx-builder.sh   # + native node
#
# The local node is created with deploy/buildkitd.toml (raised cache-mount GC
# limits). The local node alone builds both platforms quickly: the Dockerfile's
# Go stage compiles on the build platform and cross-compiles the non-native
# TARGETARCH through the Zig toolchain, so only the cheap runtime-stage steps
# still run under QEMU. A native REMOTE_ENDPOINT node is therefore optional
# (it removes those last emulated steps); when set, each node is pinned to its
# native platform so `docker buildx bake release` runs everything natively.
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
