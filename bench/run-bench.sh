#!/usr/bin/env bash
# Compare frontend + backend performance across git refs on one machine.
# Every ref is built in its own worktree and measured in interleaved rounds.
set -euo pipefail

BENCH_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${BENCH_DIR}/.." && pwd)"
# shellcheck source=lib.sh
source "${BENCH_DIR}/lib.sh"

ONLY=all
REFS=""
OUT="${BENCH_DIR}/.out"
WORKTREE_DIR="${BENCH_DIR}/.worktrees"
KEEP_WORKTREES=false
BENCH_ROUNDS="${BENCH_ROUNDS:-3}"
BENCH_CONC="${BENCH_CONC:-2}"
BENCH_REQS="${BENCH_REQS:-300}"
BENCH_REPEAT="${BENCH_REPEAT:-5}"

usage() {
  cat <<'EOF'
Usage: bench/run-bench.sh [OPTIONS]

Options:
  --refs <ref...>       Refs to compare (default: latest tag + HEAD)
  --only <stage>        all | backend | http | frontend (default: all)
  --rounds <n>          Interleaved rounds per stage (default: 3)
  --concurrency <n>     Load-generator concurrency for the http stage (default: 2)
  --requests <n>        Requests per path for the http stage (default: 300)
  --repeats <n>         Playwright repeats per viewport for the frontend stage (default: 5)
  --out <dir>           Output directory (default: bench/.out)
  --keep-worktrees      Keep bench/.worktrees after the run
  -h, --help            Show this help

Stages run in the order backend -> http -> frontend. Raw output stays under
--out; the rendered report is written to <out>/report.md and printed.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --refs)
      shift
      REFS=""
      while [[ $# -gt 0 && "$1" != --* ]]; do
        REFS="${REFS:+${REFS} }$1"
        shift
      done
      ;;
    --only)
      ONLY="$2"
      shift 2
      ;;
    --rounds)
      BENCH_ROUNDS="$2"
      shift 2
      ;;
    --concurrency)
      BENCH_CONC="$2"
      shift 2
      ;;
    --requests)
      BENCH_REQS="$2"
      shift 2
      ;;
    --repeats)
      BENCH_REPEAT="$2"
      shift 2
      ;;
    --out)
      OUT="$2"
      shift 2
      ;;
    --keep-worktrees)
      KEEP_WORKTREES=true
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

case "${ONLY}" in
  all | backend | http | frontend) ;;
  *)
    echo "--only must be all, backend, http, or frontend" >&2
    exit 2
    ;;
esac

cd "${ROOT_DIR}"

if [[ -z "${REFS}" ]]; then
  latest_tag="$(git describe --tags --abbrev=0 2>/dev/null || true)"
  REFS="${latest_tag:+${latest_tag} }HEAD"
fi

LABELS=()
SOURCES=()
SEEN_SHAS=()
for ref in ${REFS}; do
  sha="$(git rev-parse --verify --short "${ref}^{commit}")" || {
    echo "cannot resolve ref: ${ref}" >&2
    exit 2
  }
  duplicate=false
  for seen in "${SEEN_SHAS[@]:-}"; do
    if [[ "${seen}" == "${sha}" ]]; then duplicate=true; fi
  done
  if [[ "${duplicate}" == true ]]; then
    log "skipping ${ref}: same commit as an earlier ref (${sha})"
    continue
  fi
  SEEN_SHAS+=("${sha}")
  LABELS+=("$(label_for_ref "${ref}")")
  SOURCES+=("${WORKTREE_DIR}/$(label_for_ref "${ref}")")
  log "ref ${ref} -> ${sha} (label $(label_for_ref "${ref}"))"
done

if [[ ${#LABELS[@]} -lt 2 ]]; then
  echo "need at least two distinct refs to compare" >&2
  exit 2
fi

PAIRS=()
for i in "${!LABELS[@]}"; do
  PAIRS+=("${LABELS[$i]}=${SOURCES[$i]}=${SEEN_SHAS[$i]}")
done

cleanup_worktrees() {
  if [[ "${KEEP_WORKTREES}" == true ]]; then
    log "keeping worktrees under ${WORKTREE_DIR}"
    return
  fi
  for i in "${!LABELS[@]}"; do
    git worktree remove --force "${SOURCES[$i]}" >/dev/null 2>&1 || true
  done
  rmdir "${WORKTREE_DIR}" >/dev/null 2>&1 || true
}
trap cleanup_worktrees EXIT

mkdir -p "${OUT}" "${WORKTREE_DIR}"
for i in "${!LABELS[@]}"; do
  label="${LABELS[$i]}"
  git worktree remove --force "${SOURCES[$i]}" >/dev/null 2>&1 || true
  rm -rf "${SOURCES[$i]}"
  git worktree add --detach --force "${SOURCES[$i]}" "${SEEN_SHAS[$i]}" >/dev/null
  log "worktree ready for ${label}: ${SOURCES[$i]}"
done

export BENCH_ROUNDS BENCH_CONC BENCH_REQS BENCH_REPEAT ROOT_DIR BENCH_DIR

if [[ "${ONLY}" == all || "${ONLY}" == backend ]]; then
  "${BENCH_DIR}/backend-micro.sh" "${OUT}" "${PAIRS[@]}"
fi
if [[ "${ONLY}" == all || "${ONLY}" == http ]]; then
  "${BENCH_DIR}/backend-http.sh" "${OUT}" "${PAIRS[@]}"
fi
if [[ "${ONLY}" == all || "${ONLY}" == frontend ]]; then
  "${BENCH_DIR}/frontend-perf.sh" "${OUT}" "${PAIRS[@]}"
fi

node "${BENCH_DIR}/aggregate.mjs" "${OUT}" | tee "${OUT}/report.md"
log "report written to ${OUT}/report.md"
