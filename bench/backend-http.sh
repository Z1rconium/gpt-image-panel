#!/usr/bin/env bash
# End-to-end HTTP comparison: one server binary per ref, identical seeded data,
# keep-alive client, interleaved rounds.
set -euo pipefail

BENCH_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "${BENCH_DIR}/lib.sh"

OUT="$1"
shift
if [[ $# -eq 0 ]]; then
  echo "usage: backend-http.sh <out-dir> <label=src=sha>..." >&2
  exit 2
fi

ROUNDS="${BENCH_ROUNDS:-3}"
REQS="${BENCH_REQS:-300}"
CONC="${BENCH_CONC:-2}"
SEED_ROWS="${BENCH_SEED_ROWS:-5000}"
BIN="${OUT}/bin"
DATA="${OUT}/data"
RAW="${OUT}/backend-http.jsonl"
mkdir -p "${BIN}" "${DATA}"

LABELS=()
SOURCES=()
for pair in "$@"; do
  LABELS+=("${pair%%=*}")
  rest="${pair#*=}"
  SOURCES+=("${rest%%=*}")
done

require_cmd go "install Go 1.24"
require_cmd node "install Node 22+ (node:sqlite seeds the gallery)"
require_cmd curl "used for health polling"

PATHS=(
  "/health"
  "/api/version"
  "/api/gallery?page=1&page_size=20&include_counts=true"
  "/api/gallery?page=2&page_size=20&include_counts=true"
)

for i in "${!LABELS[@]}"; do
  label="${LABELS[$i]}"
  log "building server binary for ${label}"
  (
    cd "${SOURCES[$i]}/backend-go"
    CGO_ENABLED=1 go build -tags sqlite_fts5 -pgo=auto -trimpath -o "${BIN}/server-${label}" ./cmd/gpt-image-panel
  )
done

log "building load generator"
(cd "${BENCH_DIR}/loadgen" && go build -o "${BIN}/loadgen" .)

declare -A PORT=()
for i in "${!LABELS[@]}"; do
  PORT["${LABELS[$i]}"]=$((19100 + i))
done

write_env() {
  local label="$1" dir="$2"
  cat >"${dir}/env.sh" <<EOF
export DATA_DIR=${dir}
export DATABASE_FILE=${dir}/app.sqlite3
export IMAGES_DIR=${dir}/images
export THUMBNAILS_DIR=${dir}/images/thumbs
export MASKS_DIR=${dir}/images/masks
export FRONTEND_BUILD_DIR=${dir}/frontend
export ALLOW_UNAUTHENTICATED=true
export CSRF_ORIGIN_CHECK_ENABLED=false
export GRANIAN_HOST=127.0.0.1
export GRANIAN_PORT=${PORT[${label}]}
EOF
}

prepare() {
  local label="$1" dir="${DATA}/$1"
  rm -rf "${dir}"
  mkdir -p "${dir}/images" "${dir}/frontend"
  write_env "${label}" "${dir}"
  # First start creates the schema; stop, seed, then measure from a clean boot.
  (
    # shellcheck disable=SC1090,SC1091
    . "${dir}/env.sh"
    "${BIN}/server-${label}" serve >"${dir}/init.log" 2>&1 &
    echo $! >"${dir}/init.pid"
  )
  wait_for_http "http://127.0.0.1:${PORT[${label}]}/health" || {
    echo "server ${label} did not become healthy during schema creation" >&2
    tail -20 "${dir}/init.log" >&2
    exit 1
  }
  kill "$(cat "${dir}/init.pid")" 2>/dev/null || true
  sleep 1
  node "${BENCH_DIR}/seed-gallery.cjs" "${dir}/app.sqlite3" "${SEED_ROWS}" >/dev/null
  log "prepared ${label} with ${SEED_ROWS} gallery rows"
}

start() {
  local label="$1" dir="${DATA}/$1"
  (
    # shellcheck disable=SC1090,SC1091
    . "${dir}/env.sh"
    "${BIN}/server-${label}" serve >"${dir}/server.log" 2>&1 &
    echo $! >"${dir}/pid"
  )
  wait_for_http "http://127.0.0.1:${PORT[${label}]}/health" || {
    echo "server ${label} failed to start" >&2
    tail -20 "${dir}/server.log" >&2
    exit 1
  }
}

stop_all() {
  for label in "${LABELS[@]}"; do
    local pid_file="${DATA}/${label}/pid"
    if [[ -f "${pid_file}" ]]; then
      kill "$(cat "${pid_file}")" 2>/dev/null || true
      rm -f "${pid_file}"
    fi
  done
}
trap stop_all EXIT

for i in "${!LABELS[@]}"; do
  prepare "${LABELS[$i]}"
done
for i in "${!LABELS[@]}"; do
  start "${LABELS[$i]}"
done
log "all ${#LABELS[@]} servers healthy"

: >"${RAW}"
for round in $(seq 1 "${ROUNDS}"); do
  log "end-to-end HTTP: round ${round}/${ROUNDS} (${REQS} requests/path, concurrency ${CONC})"
  for k in "${!LABELS[@]}"; do
    idx=$(((k + round - 1) % ${#LABELS[@]}))
    label="${LABELS[$idx]}"
    args=()
    for p in "${PATHS[@]}"; do args+=(--path "${p}"); done
    "${BIN}/loadgen" --base "http://127.0.0.1:${PORT[${label}]}" --label "round${round}-${label}" \
      --n "${REQS}" --c "${CONC}" --warmup 20 "${args[@]}" >>"${RAW}"
  done
done

log "end-to-end HTTP results written to ${RAW}"
