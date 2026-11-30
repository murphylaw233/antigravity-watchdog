# Antigravity Watchdog (macOS)

[中文文档](README.md) | [Windows Edition](../README.en.md)

A lightweight, local-first circuit breaker, native menu bar tray, and behavioral guardrail for **Google Antigravity 2.0** on macOS (pure Node.js standard library + native Swift AppKit menu bar app; zero third-party dependencies, no root or firewall kernel hooks required).

This directory provides the macOS edition of [Antigravity Watchdog](../README.en.md), tailored for macOS workflows—including lid-close sleep, VPN disconnect/reconnect grace periods, and low memory overhead. When Antigravity encounters **sustained network outages, API retry storms, fatal auth/quota errors (401/403/429), or a looping agent**, Watchdog halts affected runs within milliseconds, records an incident snapshot, and **holds the global lock until you explicitly unlock it**.

---

## Key Features

- **Non-destructive protection**: Never force-kills `Antigravity` or `language_server`, and never writes directly to official SQLite/protobuf conversation stores.
- **Hook circuit breaker + offline latch**:
  - Fast hook client (`bin/ag-hook.mjs`) wired into `SessionStart`, `PreInvocation`, `PostInvocation`, `PreToolUse`, and `Stop`.
  - Global `TRIPPED` state and per-conversation soft pauses are atomically persisted to `~/.antigravity-watchdog-mac/state.json`. Offline locks stay enforced even if the daemon exits; when not tripped and the daemon is offline, hooks fail open cleanly.
- **Multi-signal detection + macOS sleep/VPN friendly**:
  1. Global lifecycle hooks over a `0600` local Unix Domain Socket;
  2. Read-only incremental `transcript.jsonl` classification (isolates `Malformed function call` and ordinary tool errors from network failures, and ignores Watchdog's own injected messages);
  3. Zero-quota HTTPS/TLS connectivity probe aligned with macOS `scutil --proxy`: **probes only while at least one conversation is active** (`onlyWhenActive: true`), and automatically clears failure counters and pauses probing for **45 seconds** after detecting a sleep/wake clock jump (`> 15s`) so Wi-Fi and VPN can reconnect without false trips.
- **Native macOS menu bar tray (~7 MB RAM, no Dock icon)**:
  - Compiled directly with Swift + AppKit (`LSUIElement = true`) talking over the Unix socket with zero subprocess polling;
  - Shows a live **Green / Yellow / Red / Gray** status indicator with one-click emergency trip, manual unlock, paused-session resume, and quick access to logs, config, and incident snapshots.
- **Per-conversation behavioral guardrail (Domain C · OFF by default, one-click toggle, never triggers global lock)**:
  - Matches the Windows edition: disabled by default on fresh install so heavy/long workflows are never interrupted out of the box. Toggle at any time via **Menu Bar Tray → `单任务行为保护 (Domain C)`** or `ag-watchdog.mjs behavior on|off` (persists to `config.json` and **automatically releases paused conversations when turned off**).
  - When enabled, prompts (`force_ask`) on every `10th` repeated canonical tool call (`10 / 20 / 30...` within `300s`) and enforces per-session active time / invocation / token / no-progress budgets, soft-pausing only the stuck session with `+50%` budget resume support.
- **100% local & offline-built**: Zero external npm packages, zero telemetry.

---

## Quick Start (macOS 13+)

### Requirements
- macOS 13+ (Apple Silicon or Intel)
- Node.js 18+
- Xcode Command Line Tools (`xcode-select --install`) for compiling the menu bar tray (optional; pass `--no-tray` to skip)

### Install & Start

```bash
git clone https://github.com/murphylaw233/antigravity-watchdog.git
cd antigravity-watchdog/macos

# Optional: run unit tests
npm test

# Install plugin, compile native tray app, and register launchd LaunchAgents
./scripts/install.sh
```

> `./scripts/install.sh` installs the plugin into `~/.gemini/config/plugins/antigravity-watchdog-mac/`, builds `tray/AntigravityWatchdogTray.app`, and loads both user-scoped LaunchAgents (daemon + menu bar tray).
>
> - Pass `--no-copy` to run in place from your cloned repository;
> - Pass `--no-tray` to install the background daemon only.

---

## Daily Usage & CLI

### 1. Menu Bar Tray
- **Status dot**:
  - 🟢 **Green (`NORMAL`)**: Active protection
  - 🟡 **Yellow (`DEGRADED`)**: Initial network fault observed; auto-heals after quiet period + successful turn
  - 🔴 **Red (`TRIPPED`)**: Global circuit breaker latched; requires manual unlock
  - ⚪ **Gray (`OFFLINE`)**: Background daemon not running
- Click the menu bar icon to toggle **Domain C**, trigger **Emergency Stop**, perform **Manual Unlock**, resume paused sessions (`+50%` budget), or open logs, config, and incident snapshots.

### 2. CLI Commands

```bash
WD=~/.gemini/config/plugins/antigravity-watchdog-mac/bin/ag-watchdog.mjs

node "$WD" status
node "$WD" behavior status|on|off
node "$WD" trip "Manual emergency stop"
node "$WD" unlock
node "$WD" resume --all
node "$WD" test-probe
```

### 3. Uninstall

```bash
# Unload LaunchAgents and remove installed plugin (keeps ~/.antigravity-watchdog-mac data)
./scripts/uninstall.sh

# Full removal including config, logs, and incident snapshots
./scripts/uninstall.sh --remove-data
```

---

## Default Thresholds (`~/.antigravity-watchdog-mac/config.json`)

| Domain | Trigger | Action |
| :--- | :--- | :--- |
| **Domain A · Network Recurrence** | `>= 2` independent network faults within `120s` (or `attempt N` escalation, or `3` consecutive failed active probes) | Global Hook latch; manual unlock required |
| **Domain A · Consecutive Faults** | `>= 3` consecutive network faults within `300s` without a `SUCCESS_TURN` | Same as above |
| **Domain A · Sleep/VPN Grace** | Probes skipped while idle (`onlyWhenActive: true`); sleep/wake clock jump (`> 15s`) resets probe counter and pauses probing for `45s` | Prevents false trips after lid-close VPN drops |
| **Domain A · Auto-Heal** | `120s` fault-free + `>= 1` `SUCCESS_TURN` while `DEGRADED` | Returns to `NORMAL` |
| **Domain B · Fatal Errors** | HTTP `401/403` auth failure or `429` quota exhaustion | Immediate global trip (zero tolerance) |
| **Domain C · Behavior Guard (OFF by default, toggleable)** | When enabled: same tool+args reaching multiples of `10` (`10/20/30...`) in `300s` (`force_ask`); `45` active min / `80` turns / `50M` total tokens / `5M` uncached tokens / `25` min no progress | Prompt or soft-pause that conversation only; `+50%` resume or auto-release when toggled off |

---

## License

Shares the repository root [MIT License](../LICENSE).
