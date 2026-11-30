#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
SRC="${ROOT_DIR}/tray/AntigravityWatchdogTray.swift"
OUT_DIR="${ROOT_DIR}/tray/AntigravityWatchdogTray.app/Contents/MacOS"
OUT_BIN="${OUT_DIR}/AntigravityWatchdogTray"

if ! command -v swiftc >/dev/null 2>&1; then
  echo "Error: swiftc not found. Install Xcode Command Line Tools via: xcode-select --install" >&2
  exit 1
fi

mkdir -p "${OUT_DIR}"
echo "Building native macOS menu bar tray..."
swiftc -O -swift-version 5 -framework Cocoa "${SRC}" -o "${OUT_BIN}"
chmod +x "${OUT_BIN}"
echo "Built: ${OUT_BIN}"
