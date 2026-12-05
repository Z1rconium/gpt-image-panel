#!/usr/bin/env bash
# Shared helpers for the benchmark stages. Sourced, not executed.

log() { printf '[bench] %s\n' "$*" >&2; }

# Ref name -> filesystem- and table-safe label (v3.0.1, HEAD -> head, feat/x -> feat_x).
label_for_ref() {
  local ref="$1"
  if [ "$ref" = "HEAD" ]; then
    printf 'head'
    return
  fi
  printf '%s' "$ref" | sed -e 's#[/[:space:]]#_#g'
}

# Requires a running server; polls /health up to 20s.
wait_for_http() {
  local url="$1" attempts="${2:-40}"
  for _ in $(seq 1 "$attempts"); do
    if curl -sf -o /dev/null "$url"; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

require_cmd() {
  local name="$1" hint="${2:-}"
  if ! command -v "$name" >/dev/null 2>&1; then
    printf 'missing dependency: %s%s\n' "$name" "${hint:+ ($hint)}" >&2
    exit 1
  fi
}
