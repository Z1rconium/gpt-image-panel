#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
OUT_PROFILE="${GO_DIR}/cmd/gpt-image-panel/default.pgo"
TMP_PROFILE="$(mktemp "${TMPDIR:-/tmp}/default.pgo.XXXXXX")"
TMP_TEST_BIN="$(mktemp "${TMPDIR:-/tmp}/gateway.test.XXXXXX")"
trap 'rm -f "${TMP_PROFILE}" "${TMP_TEST_BIN}"' EXIT

cd "${GO_DIR}"
echo "Collecting PGO profile via BenchmarkPGOWorkload..."
CGO_ENABLED=1 go test -tags sqlite_fts5 -pgo=off -run='^$' -bench='^BenchmarkPGOWorkload$' -benchtime=3s -o "${TMP_TEST_BIN}" -cpuprofile="${TMP_PROFILE}" ./internal/api/gateway >/dev/null

if [[ ! -s "${TMP_PROFILE}" ]]; then
  echo "error: collected profile is empty" >&2
  exit 1
fi

go tool pprof -top -nodecount=15 "${TMP_PROFILE}" | head -n 22
mv "${TMP_PROFILE}" "${OUT_PROFILE}"
chmod 0644 "${OUT_PROFILE}"
echo "Wrote ${OUT_PROFILE} ($(wc -c < "${OUT_PROFILE}") bytes)"
