#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SRC_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
TARGET_DIR="${HOME}/.gemini/config/plugins/antigravity-watchdog-mac"
DATA_DIR="${WATCHDOG_DATA_DIR:-${HOME}/.antigravity-watchdog-mac}"
LAUNCH_DIR="${HOME}/Library/LaunchAgents"
DAEMON_PLIST="${LAUNCH_DIR}/com.antigravity.watchdog.mac.plist"
TRAY_PLIST="${LAUNCH_DIR}/com.antigravity.watchdog.mac.tray.plist"

NO_COPY=0
NO_TRAY=0

for arg in "$@"; do
  case "$arg" in
    --no-copy) NO_COPY=1 ;;
    --no-tray) NO_TRAY=1 ;;
    -h|--help)
      echo "Usage: ./scripts/install.sh [--no-copy] [--no-tray]"
      echo "  --no-copy  Install LaunchAgents pointing to the current directory (skip copying to ~/.gemini/config/plugins)"
      echo "  --no-tray  Install background daemon only (skip building and launching the macOS menu bar tray)"
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 1
      ;;
  esac
done

NODE_BIN="${WATCHDOG_NODE_BIN:-$(command -v node || true)}"
if [[ -z "${NODE_BIN}" ]]; then
  echo "Error: Node.js (>= 18) not found in PATH." >&2
  exit 1
fi

INSTALL_DIR="${TARGET_DIR}"
if [[ "${NO_COPY}" -eq 1 ]]; then
  INSTALL_DIR="${SRC_DIR}"
else
  mkdir -p "$(dirname "${TARGET_DIR}")"
  if [[ "$(cd "${SRC_DIR}" && pwd -P)" != "$(mkdir -p "${TARGET_DIR}" && cd "${TARGET_DIR}" && pwd -P)" ]]; then
    echo "Installing plugin files to ${TARGET_DIR}..."
    rsync -a --delete \
      --exclude '.git' \
      --exclude '.DS_Store' \
      --exclude 'node_modules' \
      --exclude 'tray/AntigravityWatchdogTray.app/Contents/MacOS/AntigravityWatchdogTray' \
      "${SRC_DIR}/" "${TARGET_DIR}/"
  fi
fi

chmod +x "${INSTALL_DIR}/bin/ag-watchdog.mjs" "${INSTALL_DIR}/bin/ag-hook.mjs" "${INSTALL_DIR}/scripts/"*.sh
mkdir -p "${DATA_DIR}/incidents" "${LAUNCH_DIR}"

if [[ "${NO_TRAY}" -eq 0 ]]; then
  if command -v swiftc >/dev/null 2>&1; then
    "${INSTALL_DIR}/scripts/build-tray.sh"
  else
    echo "Warning: swiftc not found; skipping menu bar tray build (install Xcode CLI tools to enable it)." >&2
    NO_TRAY=1
  fi
fi

cat > "${DAEMON_PLIST}" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.antigravity.watchdog.mac</string>
  <key>ProgramArguments</key>
  <array>
    <string>${NODE_BIN}</string>
    <string>${INSTALL_DIR}/bin/ag-watchdog.mjs</string>
    <string>daemon</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>ThrottleInterval</key>
  <integer>5</integer>
  <key>ProcessType</key>
  <string>Background</string>
  <key>StandardOutPath</key>
  <string>${DATA_DIR}/launchd.log</string>
  <key>StandardErrorPath</key>
  <string>${DATA_DIR}/launchd.log</string>
</dict>
</plist>
EOF

UID_NUM="$(id -u)"
launchctl bootout "gui/${UID_NUM}" "${DAEMON_PLIST}" 2>/dev/null || true
launchctl bootstrap "gui/${UID_NUM}" "${DAEMON_PLIST}"

if [[ "${NO_TRAY}" -eq 0 ]]; then
  cat > "${TRAY_PLIST}" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.antigravity.watchdog.mac.tray</string>
  <key>ProgramArguments</key>
  <array>
    <string>${INSTALL_DIR}/tray/AntigravityWatchdogTray.app/Contents/MacOS/AntigravityWatchdogTray</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>WATCHDOG_NODE_BIN</key>
    <string>${NODE_BIN}</string>
  </dict>
  <key>LimitLoadToSessionType</key>
  <string>Aqua</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <dict>
    <key>SuccessfulExit</key>
    <false/>
  </dict>
  <key>ProcessType</key>
  <string>Interactive</string>
  <key>StandardOutPath</key>
  <string>${DATA_DIR}/tray.log</string>
  <key>StandardErrorPath</key>
  <string>${DATA_DIR}/tray.log</string>
</dict>
</plist>
EOF
  launchctl bootout "gui/${UID_NUM}" "${TRAY_PLIST}" 2>/dev/null || true
  launchctl bootstrap "gui/${UID_NUM}" "${TRAY_PLIST}"
fi

sleep 1
echo "Installed Antigravity Watchdog (macOS):"
"${NODE_BIN}" "${INSTALL_DIR}/bin/ag-watchdog.mjs" status
