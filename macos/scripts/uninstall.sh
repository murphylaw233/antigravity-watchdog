#!/usr/bin/env bash
set -euo pipefail

TARGET_DIR="${HOME}/.gemini/config/plugins/antigravity-watchdog-mac"
DATA_DIR="${WATCHDOG_DATA_DIR:-${HOME}/.antigravity-watchdog-mac}"
LAUNCH_DIR="${HOME}/Library/LaunchAgents"
DAEMON_PLIST="${LAUNCH_DIR}/com.antigravity.watchdog.mac.plist"
TRAY_PLIST="${LAUNCH_DIR}/com.antigravity.watchdog.mac.tray.plist"

REMOVE_DATA=0
KEEP_PLUGIN=0

for arg in "$@"; do
  case "$arg" in
    --remove-data) REMOVE_DATA=1 ;;
    --keep-plugin) KEEP_PLUGIN=1 ;;
    -h|--help)
      echo "Usage: ./scripts/uninstall.sh [--remove-data] [--keep-plugin]"
      echo "  --remove-data  Also delete ${DATA_DIR} (logs, config, and incident snapshots)"
      echo "  --keep-plugin  Unload LaunchAgents only; keep ${TARGET_DIR}"
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 1
      ;;
  esac
done

UID_NUM="$(id -u)"
launchctl bootout "gui/${UID_NUM}/com.antigravity.watchdog.mac.tray" 2>/dev/null || true
launchctl bootout "gui/${UID_NUM}/com.antigravity.watchdog.mac" 2>/dev/null || true
for plist in "${TRAY_PLIST}" "${DAEMON_PLIST}"; do
  if [[ -f "${plist}" ]]; then
    launchctl bootout "gui/${UID_NUM}" "${plist}" 2>/dev/null || true
    rm -f "${plist}"
    echo "Removed LaunchAgent: ${plist}"
  fi
done

if [[ "${KEEP_PLUGIN}" -eq 0 && ( -d "${TARGET_DIR}" || -L "${TARGET_DIR}" ) ]]; then
  rm -rf "${TARGET_DIR}"
  echo "Removed plugin directory: ${TARGET_DIR}"
fi

if [[ "${REMOVE_DATA}" -eq 1 && -d "${DATA_DIR}" ]]; then
  CLEAN_DATA="${DATA_DIR%/}"
  HOME_CLEAN="${HOME%/}"
  if [[ -z "${CLEAN_DATA}" || "${CLEAN_DATA}" == "/" || "${CLEAN_DATA}" == "." || "${CLEAN_DATA}" == ".." || "${CLEAN_DATA}" == "${HOME_CLEAN}" ]]; then
    echo "Error: Refusing to delete unsafe WATCHDOG_DATA_DIR: ${DATA_DIR}" >&2
    exit 1
  fi
  RESOLVED_DATA="$(cd "${DATA_DIR}" 2>/dev/null && pwd -P || true)"
  if [[ -z "${RESOLVED_DATA}" || "${RESOLVED_DATA}" == "/" || "${RESOLVED_DATA}" == "${HOME_CLEAN}" ]]; then
    echo "Error: Refusing to delete unsafe resolved data dir: ${RESOLVED_DATA:-$DATA_DIR}" >&2
    exit 1
  fi
  rm -rf "${DATA_DIR}"
  echo "Removed data directory: ${DATA_DIR}"
else
  echo "Kept logs & incident snapshots in: ${DATA_DIR}"
fi

echo "Uninstall complete."
