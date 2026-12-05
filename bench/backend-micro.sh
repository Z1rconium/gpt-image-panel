#!/usr/bin/env bash
# Go microbenchmarks for every compared ref, in interleaved rounds.
# Benchmark binaries are prebuilt so compilation never lands inside a measurement.
set -euo pipefail

BENCH_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "${BENCH_DIR}/lib.sh"

OUT="$1"
shift
if [[ $# -eq 0 ]]; then
  echo "usage: backend-micro.sh <out-dir> <label=src=sha>..." >&2
  exit 2
fi

ROUNDS="${BENCH_ROUNDS:-3}"
BIN="${OUT}/bin"
RAW="${OUT}/backend-micro.txt"
mkdir -p "${BIN}"

LABELS=()
SOURCES=()
for pair in "$@"; do
  LABELS+=("${pair%%=*}")
  rest="${pair#*=}"
  SOURCES+=("${rest%%=*}")
done

require_cmd go "install Go 1.24"
require_cmd pkg-config "needed for the CGO/libvips build"

if ! pkg-config --exists vips; then
  echo "libvips headers are missing (install libvips-dev); the imaging benchmarks need them" >&2
  exit 1
fi

build_binary() {
  local label="$1" src="$2"
  (
    cd "${src}/backend-go"
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/gateway-${label}.test" ./internal/api/gateway
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/imagejobs-${label}.test" ./internal/store/imagejobs
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/httpx-${label}.test" ./internal/integrations/httpx
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/vips-${label}.test" ./spikes/libvips
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/gallery-${label}.test" ./internal/store/gallery
  )
}

for i in "${!LABELS[@]}"; do
  log "building Go benchmark binaries for ${LABELS[$i]}"
  build_binary "${LABELS[$i]}" "${SOURCES[$i]}" || {
    echo "failed to build benchmark binaries for ${LABELS[$i]}" >&2
    exit 1
  }
done

: > "${RAW}"

# Rotate the ref order every round so drift spreads across refs instead of
# landing on whichever ref happens to run last.
for round in $(seq 1 "${ROUNDS}"); do
  log "backend microbenchmarks: round ${round}/${ROUNDS}"
  for k in "${!LABELS[@]}"; do
    idx=$(((k + round - 1) % ${#LABELS[@]}))
    label="${LABELS[$idx]}"
    src="${SOURCES[$idx]}"
    pkg="${src}/backend-go"

    echo "--- round ${round} ${label} gateway" >>"${RAW}"
    "${BIN}/gateway-${label}.test" -test.run '^$' \
      -test.bench '^(BenchmarkPGOWorkload|BenchmarkGatewayOverhead)$' \
      -test.benchtime 1s -test.count 1 -test.benchmem >>"${RAW}" 2>&1

    echo "--- round ${round} ${label} imagejobs" >>"${RAW}"
    (
      cd "${pkg}/internal/store/imagejobs" &&
        "${BIN}/imagejobs-${label}.test" -test.run '^$' \
          -test.bench '^BenchmarkUpdateImageJobUnitProgress_SingleVsGroupCommit$/^Single$/^conc=(8|16)$' \
          -test.benchtime 1s -test.count 1 -test.benchmem
    ) >>"${RAW}" 2>&1

    echo "--- round ${round} ${label} httpx" >>"${RAW}"
    (
      cd "${pkg}/internal/integrations/httpx" &&
        "${BIN}/httpx-${label}.test" -test.run '^$' -test.bench '^BenchmarkClientPool' \
          -test.benchtime 1s -test.count 1 -test.benchmem
    ) >>"${RAW}" 2>&1

    echo "--- round ${round} ${label} thumbnails" >>"${RAW}"
    (
      cd "${pkg}/spikes/libvips" &&
        "${BIN}/vips-${label}.test" -test.run '^$' -test.bench '^BenchmarkThumbnail' \
          -test.benchtime 1s -test.count 1 -test.benchmem
    ) >>"${RAW}" 2>&1

    echo "--- round ${round} ${label} gallery" >>"${RAW}"
    (
      cd "${pkg}/internal/store/gallery" &&
        RUN_GO_BENCHMARKS=true "${BIN}/gallery-${label}.test" \
          -test.run '^TestGalleryQueryBenchmarks$' -test.v
    ) >>"${RAW}" 2>&1
  done
done

log "backend microbenchmarks written to ${RAW}"
