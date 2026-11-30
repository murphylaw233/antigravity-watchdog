# Antigravity Watchdog

[中文文档](README.md) | [macOS Edition](macos/README.en.md)

> Looking for macOS? See [macos/README.en.md](macos/README.en.md) (pure Node.js + native Swift menu bar tray with one-command install).

Standalone Windows monitoring and two-stage circuit-breaker protection for the **Google Antigravity 2.0 Desktop App**, written in pure Go (`CGO_ENABLED=0`) with zero external runtime dependencies.

When Antigravity hits sustained network outages, API retry storms, fatal auth/quota errors (`401`/`403`/`429`), or single-agent spinning loops, Antigravity Watchdog halts **all** active conversations and subagents within milliseconds, saves forensic incident snapshots, and **latches permanently until manually unlocked by the user**.

---

## Highlights

- **Non-destructive braking**: Never kills `Antigravity.exe` / `language_server.exe` and never mutates Antigravity's conversation databases or workspace files.
- **Two-Stage Braking**:
  - **Stage 1 (Soft Hook Latch)**: Ultra-fast `ag-hook.exe` (`<30ms` cold start, no HTTP/WFP/GUI imports) reads protected `state.json` and immediately terminates `PreInvocation` / `PostInvocation` and denies `PreToolUse` even while the background service is offline.
  - **Stage 2 (Zero-Residue Dynamic WFP Gate)**: If any turn stays `IN_FLIGHT` for `2s` after an auto-trip (or `0s` on manual emergency stop), opens a `FWPM_SESSION_FLAG_DYNAMIC` session blocking non-loopback traffic for `language_server.exe` while permitting `127.0.0.1` / `::1`, plus 3-pass `SetTcpEntry` sweeps to tear down stuck sockets. Windows Base Filtering Engine automatically removes all rules on unlock, exit, or crash.
- **Four Orthogonal Detection Channels**:
  1. Global `hooks.json` lifecycle stream over SDDL-protected named pipes (`PIPE_REJECT_REMOTE_CLIENTS`).
  2. Read-only incremental `transcript.jsonl` classifier (isolating network/auth/quota errors from normal tool errors and self-injected messages).
  3. Zero-quota adaptive HTTPS/TLS upstream probe (`8s` active / `60s` idle) aligned with user-session WinINET proxy / TUN routing.
  4. `language_server.exe` parent/path validation + `:443` TCP churn telemetry for silent mid-request hangs.
- **Per-Conversation Behavioral Guardrails (Domain C, OFF by default, one-click Tray/CLI toggle)**: Heavy workflows never get interrupted by invocation/time/token/tool caps out of the box (while Domain A network and Domain B `401`/`403`/`429` protection stay always active). Toggle anytime from the tray menu or `ag-watchdog.exe behavior on|off`; when enabled, detects repeated canonical SHA-256 tool calls (`10/20/30...` within `300s` with project/prompt summary and one-click ignore), prolonged lack of progress, and dual budgets without touching global network access.

---

## Quick Start (Windows 10/11 amd64)

### 1. Download or Build

- **Option A (Release Zip)**: Download `antigravity-watchdog-<version>-windows-amd64.zip` from [GitHub Releases](https://github.com/murphylaw233/antigravity-watchdog/releases) and extract it anywhere.
- **Option B (From Source, Go 1.23+)**:
  ```powershell
  powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1
  ```

### 2. Verify WFP Safety & Install (Administrator PowerShell)

```powershell
# 1) (Recommended) Self-test WFP loopback-permit / outbound-block / zero-residue cleanup
#    against a disposable child target (_wfp-probe-target). Live Antigravity is untouched.
.\ag-watchdog.exe verify-wfp

# 2) Install Windows Service + logon Tray task + ProgramData ACLs + safe hooks.json merge
#    (Automatically stages binaries into C:\Program Files\AntigravityWatchdog\)
.\ag-watchdog.exe install

# 3) Launch Tray immediately for the current session (starts automatically on future logons)
Start-Process "C:\Program Files\AntigravityWatchdog\ag-watchdog.exe" -ArgumentList "tray"
```

### 3. Daily Operation & Uninstall

- **Tray States**: Green = `NORMAL`, Yellow = `DEGRADED`, Red = `TRIPPED` (manual unlock required).
- **Manual Unlock**: Right-click the red tray icon → `手动解锁并恢复监控...` (or run `ag-watchdog.exe unlock`).
- **Uninstall**:
  ```powershell
  "C:\Program Files\AntigravityWatchdog\ag-watchdog.exe" uninstall --remove-data
  ```

## Packaging a Release Zip

```powershell
powershell -ExecutionPolicy Bypass -File .\scripts\package-release.ps1 -Version v1.0.0
```

Produces `dist\antigravity-watchdog-v1.0.0-windows-amd64.zip` and `dist\SHA256SUMS.txt`.

## License

[MIT](LICENSE)
