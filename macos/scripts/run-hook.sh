#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DATA_DIR="${WATCHDOG_DATA_DIR:-${HOME}/.antigravity-watchdog-mac}"
export PATH="/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:${PATH:-}"

NODE_BIN="${WATCHDOG_NODE_BIN:-}"
if [[ -z "${NODE_BIN}" && -f "${DATA_DIR}/node_bin" ]]; then
  CACHED_NODE="$(tr -d '\r\n' < "${DATA_DIR}/node_bin" 2>/dev/null || true)"
  if [[ -n "${CACHED_NODE}" && -x "${CACHED_NODE}" ]]; then
    NODE_BIN="${CACHED_NODE}"
  fi
fi
if [[ -z "${NODE_BIN}" ]]; then
  NODE_BIN="$(command -v node || true)"
fi

if [[ -n "${NODE_BIN}" && -x "${NODE_BIN}" ]]; then
  exec "${NODE_BIN}" "${SCRIPT_DIR}/../bin/ag-hook.mjs"
fi

# Fail-open cleanly matching Antigravity hook contract if node cannot be located
if grep -q '"PreToolUse"'; then
  printf '{"decision":"allow"}'
else
  printf '{}'
fi
