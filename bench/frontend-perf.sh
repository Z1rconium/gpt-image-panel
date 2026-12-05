#!/usr/bin/env bash
# Frontend comparison: production build, bundle budgets, and runtime vitals from
# the repo's own Playwright perf spec, served per ref by vite preview.
set -euo pipefail

BENCH_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${BENCH_DIR}/.." && pwd)"
# shellcheck source=lib.sh
source "${BENCH_DIR}/lib.sh"

OUT="$1"
shift
if [[ $# -eq 0 ]]; then
  echo "usage: frontend-perf.sh <out-dir> <label=src=sha>..." >&2
  exit 2
fi

REPEATS="${BENCH_REPEAT:-5}"
RAW="${OUT}/frontend.txt"
mkdir -p "${OUT}"

LABELS=()
SOURCES=()
for pair in "$@"; do
  LABELS+=("${pair%%=*}")
  rest="${pair#*=}"
  SOURCES+=("${rest%%=*}")
done

require_cmd node "install Node 22+"
require_cmd npm "install Node 22+"

: >"${RAW}"

for i in "${!LABELS[@]}"; do
  label="${LABELS[$i]}"
  src="${SOURCES[$i]}"
  fe="${src}/frontend"
  res="${OUT}/${label}"
  mkdir -p "${res}"

  if [[ ! -d "${fe}/node_modules" ]]; then
    # Reuse the primary checkout's install when the lockfile is identical;
    # otherwise do a real install so each ref builds with its own dependency tree.
    if cmp -s "${ROOT_DIR}/frontend/package-lock.json" "${fe}/package-lock.json" &&
      [[ -d "${ROOT_DIR}/frontend/node_modules" ]]; then
      ln -s "${ROOT_DIR}/frontend/node_modules" "${fe}/node_modules"
      log "${label}: reusing primary checkout node_modules"
    else
      log "${label}: installing frontend dependencies (npm ci)"
      (cd "${fe}" && npm ci --no-audit --no-fund >"${res}/npm-ci.log" 2>&1)
    fi
  fi

  log "${label}: building frontend"
  (cd "${fe}" && ./node_modules/.bin/svelte-kit sync && npm run build) >"${res}/build.log" 2>&1

  log "${label}: bundle budget + dist sizes"
  (cd "${fe}" && node scripts/bundle-budget.mjs) >"${res}/bundle-budget.txt" 2>&1 || true
  (cd "${fe}" &&
    node -e '
      const { readdirSync, readFileSync, statSync } = require("node:fs");
      const { join } = require("node:path");
      const { gzipSync } = require("node:zlib");
      const walk = (dir, acc = []) => {
        for (const e of readdirSync(dir, { withFileTypes: true })) {
          const p = join(dir, e.name);
          if (e.isDirectory()) walk(p, acc);
          else acc.push(p);
        }
        return acc;
      };
      const files = walk("build");
      const groups = { js: [], css: [], html: [] };
      for (const f of files) {
        if (f.endsWith(".js")) groups.js.push(f);
        else if (f.endsWith(".css")) groups.css.push(f);
        else if (f.endsWith(".html")) groups.html.push(f);
      }
      const gz = (l) => l.reduce((s, f) => s + gzipSync(readFileSync(f)).length, 0);
      const raw = (l) => l.reduce((s, f) => s + statSync(f).size, 0);
      for (const k of ["js", "css", "html"]) {
        console.log(`${k}: files=${groups[k].length} raw=${raw(groups[k])} gzip=${gz(groups[k])}`);
      }
      console.log(`all: files=${files.length} raw=${raw(files)} gzip=${gz(files)}`);
    ') >"${res}/dist-sizes.txt" 2>&1

  port=$((4173 + i))
  log "${label}: serving build on 127.0.0.1:${port} and running Playwright"
  (cd "${fe}" && exec ./node_modules/.bin/vite preview --host 127.0.0.1 --port "${port}" >"${res}/preview.log" 2>&1) &
  preview_pid=$!
  if ! wait_for_http "http://127.0.0.1:${port}/" 60; then
    echo "${label}: vite preview did not come up" >&2
    tail -20 "${res}/preview.log" >&2
    kill "${preview_pid}" 2>/dev/null || true
    exit 1
  fi

  if [[ -d "${fe}/.playwright-browsers" ]]; then
    export PLAYWRIGHT_BROWSERS_PATH="${fe}/.playwright-browsers"
  fi
  (
    cd "${fe}"
    PERF_TESTDIR="${fe}/tests/perf" \
      PERF_OUTDIR="${res}/test-results" \
      PERF_BASEURL="http://127.0.0.1:${port}" \
      PLAYWRIGHT_JSON_OUTPUT_NAME="${res}/pw-report.json" \
      ./node_modules/.bin/playwright test --config "${BENCH_DIR}/playwright.perf.config.mjs" \
      home.spec.ts --repeat-each="${REPEATS}" --reporter=json
  ) >"${res}/pw-run.log" 2>&1 || {
    echo "${label}: Playwright perf run failed" >&2
    tail -30 "${res}/pw-run.log" >&2
    kill "${preview_pid}" 2>/dev/null || true
    exit 1
  }

  kill "${preview_pid}" 2>/dev/null || true
  wait "${preview_pid}" 2>/dev/null || true
  echo "${label} done" >>"${RAW}"
done

log "frontend results written under ${OUT}"
