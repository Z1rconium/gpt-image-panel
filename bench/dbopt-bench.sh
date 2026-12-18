#!/usr/bin/env bash
# DB optimization A/B microbenchmarks (plan/db-optimization-2026-12-18.md B0).
#
# Builds the store-layer benchmark binaries for two git refs in separate
# worktrees, overlays the SAME dbopt benchmark test files and fixed-seed
# storetest package into both so each ref is measured by identical benchmark
# code and identical seed data, then runs interleaved rounds and reports with
# benchstat.
#
# Usage:
#   bench/dbopt-bench.sh --refs <baseline> <candidate> [options]
#
# Options:
#   --refs A B        Two git refs to compare (required).
#   --rounds N        Interleaved rounds (default 5).
#   --scale S         Comma-separated gallery row counts (default 20000).
#   --bench REGEX     Benchmark name filter (default all Dbopt benchmarks).
#   --benchtime D     Go benchtime per benchmark (default 1s).
#   --out DIR         Output directory (default bench/.out/dbopt).
#   --keep-worktrees  Leave bench/.worktrees/dbopt behind for inspection.
set -euo pipefail

BENCH_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${BENCH_DIR}/.." && pwd)"
# shellcheck source=lib.sh
source "${BENCH_DIR}/lib.sh"

REFS=()
ROUNDS="${DBOPT_ROUNDS:-5}"
SCALE="${DBOPT_SCALE:-20000}"
BENCH_FILTER="${DBOPT_BENCH:-Dbopt}"
BENCHTIME="${DBOPT_BENCHTIME:-1s}"
OUT="${BENCH_DIR}/.out/dbopt"
KEEP_WORKTREES=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --refs) REFS=("$2" "$3"); shift 3 ;;
    --rounds) ROUNDS="$2"; shift 2 ;;
    --scale) SCALE="$2"; shift 2 ;;
    --bench) BENCH_FILTER="$2"; shift 2 ;;
    --benchtime) BENCHTIME="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    --keep-worktrees) KEEP_WORKTREES=1; shift ;;
    *) echo "unknown flag: $1" >&2; exit 2 ;;
  esac
done

if [[ ${#REFS[@]} -ne 2 ]]; then
  echo "usage: dbopt-bench.sh --refs <baseline> <candidate> [--rounds N] [--scale S]" >&2
  exit 2
fi

require_cmd go "install Go 1.24"
require_cmd git "need git worktrees"
BENCHSTAT="$(command -v benchstat || true)"
if [[ -z "${BENCHSTAT}" && -x "$(go env GOPATH)/bin/benchstat" ]]; then
  BENCHSTAT="$(go env GOPATH)/bin/benchstat"
fi

BASELINE="${REFS[0]}"
CANDIDATE="${REFS[1]}"
BASE_LABEL="$(label_for_ref "${BASELINE}")"
CAND_LABEL="$(label_for_ref "${CANDIDATE}")"

WT_ROOT="${BENCH_DIR}/.worktrees/dbopt"
BIN="${OUT}/bin"
RAW="${OUT}/raw.txt"
mkdir -p "${BIN}" "${WT_ROOT}"
: >"${RAW}"

# Benchmark source files overlaid into BOTH worktrees so each ref runs
# identical benchmark code and seed. Paths are relative to backend-go/.
OVERLAY_FILES=(
  "internal/store/storetest/storetest.go"
  "internal/store/gallery/dbopt_bench_test.go"
  "internal/store/db/dbopt_bench_test.go"
  "internal/store/imagejobs/dbopt_bench_test.go"
)

cleanup() {
  if [[ ${KEEP_WORKTREES} -eq 0 ]]; then
    for label in "${BASE_LABEL}" "${CAND_LABEL}"; do
      git -C "${REPO_ROOT}" worktree remove --force "${WT_ROOT}/${label}" >/dev/null 2>&1 || true
    done
  fi
}
trap cleanup EXIT

setup_ref() {
  local ref="$1" label="$2" dir="${WT_ROOT}/$2"
  rm -rf "${dir}"
  git -C "${REPO_ROOT}" worktree add --detach "${dir}" "${ref}" >/dev/null 2>&1
  # Overlay identical benchmark code + seed into this ref.
  for f in "${OVERLAY_FILES[@]}"; do
    mkdir -p "${dir}/backend-go/$(dirname "${f}")"
    cp "${REPO_ROOT}/backend-go/${f}" "${dir}/backend-go/${f}"
  done
  printf '%s' "${dir}"
}

build_ref() {
  local label="$1" dir="$2"
  log "building dbopt benchmark binaries for ${label}"
  (
    cd "${dir}/backend-go"
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/gallery-${label}.test" ./internal/store/gallery
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/db-${label}.test" ./internal/store/db
    CGO_ENABLED=1 go test -c -tags sqlite_fts5 -pgo=off -o "${BIN}/imagejobs-${label}.test" ./internal/store/imagejobs
  )
}

BASE_DIR="$(setup_ref "${BASELINE}" "${BASE_LABEL}")"
CAND_DIR="$(setup_ref "${CANDIDATE}" "${CAND_LABEL}")"
build_ref "${BASE_LABEL}" "${BASE_DIR}"
build_ref "${CAND_LABEL}" "${CAND_DIR}"

# Record the environment alongside the raw numbers (B0 requirement).
{
  echo "# dbopt environment"
  echo "# baseline=${BASELINE} candidate=${CANDIDATE}"
  echo "# date=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "# go=$(go version)"
  echo "# arch=$(uname -m) cpus=$(nproc)"
  echo "# scale=${SCALE} benchtime=${BENCHTIME} rounds=${ROUNDS}"
  echo "# sqlite=$(cd "${CAND_DIR}/backend-go" && go list -m github.com/mattn/go-sqlite3 2>/dev/null || echo unknown)"
} >>"${RAW}"

run_ref() {
  local label="$1" dir="$2" round="$3"
  local pkg_dir="${dir}/backend-go"
  echo "--- round ${round} ${label} gallery ---" >>"${RAW}"
  (
    cd "${pkg_dir}/internal/store/gallery"
    DBOPT_SCALE="${SCALE}" "${BIN}/gallery-${label}.test" \
      -test.run '^$' -test.bench "${BENCH_FILTER}" \
      -test.benchtime "${BENCHTIME}" -test.count 1 -test.benchmem
  ) >>"${RAW}" 2>&1
  echo "--- round ${round} ${label} db ---" >>"${RAW}"
  (
    cd "${pkg_dir}/internal/store/db"
    DBOPT_SCALE="${SCALE}" "${BIN}/db-${label}.test" \
      -test.run '^$' -test.bench "${BENCH_FILTER}" \
      -test.benchtime "${BENCHTIME}" -test.count 1 -test.benchmem
  ) >>"${RAW}" 2>&1
  echo "--- round ${round} ${label} imagejobs ---" >>"${RAW}"
  (
    cd "${pkg_dir}/internal/store/imagejobs"
    DBOPT_SCALE="${SCALE}" "${BIN}/imagejobs-${label}.test" \
      -test.run '^$' -test.bench "${BENCH_FILTER}" \
      -test.benchtime "${BENCHTIME}" -test.count 1 -test.benchmem
  ) >>"${RAW}" 2>&1
}

# Interleave rounds, rotating which ref runs first so machine drift spreads.
for round in $(seq 1 "${ROUNDS}"); do
  log "dbopt round ${round}/${ROUNDS}"
  if [[ $((round % 2)) -eq 1 ]]; then
    run_ref "${BASE_LABEL}" "${BASE_DIR}" "${round}"
    run_ref "${CAND_LABEL}" "${CAND_DIR}" "${round}"
  else
    run_ref "${CAND_LABEL}" "${CAND_DIR}" "${round}"
    run_ref "${BASE_LABEL}" "${BASE_DIR}" "${round}"
  fi
done

log "raw written to ${RAW}"

# Split the interleaved raw log into per-ref files for benchstat.
for label in "${BASE_LABEL}" "${CAND_LABEL}"; do
  awk -v label="${label}" '
    /^--- round [0-9]+ / { keep = ($0 ~ (" " label " ")) }
    keep { print }
  ' "${RAW}" >"${OUT}/${label}.txt"
done

if [[ -n "${BENCHSTAT}" ]]; then
  log "benchstat ${BASE_LABEL} vs ${CAND_LABEL}"
  {
    echo "# dbopt benchstat: ${BASELINE} (${BASE_LABEL}) vs ${CANDIDATE} (${CAND_LABEL})"
    echo "# scale=${SCALE} rounds=${ROUNDS} benchtime=${BENCHTIME}"
    echo
    "${BENCHSTAT}" "${OUT}/${BASE_LABEL}.txt" "${OUT}/${CAND_LABEL}.txt"
  } | tee "${OUT}/report.md"
else
  log "benchstat not found; raw per-ref logs are in ${OUT}/"
fi
