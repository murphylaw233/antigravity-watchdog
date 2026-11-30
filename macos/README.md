# Antigravity Watchdog (macOS)

[English Documentation](README.en.md) | [Windows 原版文档](../README.md)

独立运行于 macOS 的 **Google Antigravity 2.0** 轻量熔断与行为护栏插件（纯 Node.js 标准库 + 原生 Swift 菜单栏托盘，零第三方依赖，无需 root / 防火墙内核权限）。

本目录为 [Antigravity Watchdog](../README.md) 的 macOS 适配版，针对 macOS 使用习惯（含合盖休眠、VPN 断开重连与低内存环境）做了专门适配。当 Antigravity 出现**持续断网、API 重试风暴、认证失效/额度耗尽（401/403/429）或单个 Agent 原地打转**时，Watchdog 会在毫秒级自动拦截并保存事故快照，**并在网络恢复后保持全局锁定，必须由用户手动确认解锁**。

---

## 核心特性

- **不杀主进程、不破坏会话库**：不粗暴结束 `Antigravity` / `language_server`，不直接写入官方 SQLite / protobuf 会话文件。
- **Hook 软熔断 + 离线防失效锁存**：
  - 极速 Hook 客户端 `bin/ag-hook.mjs` 通过 `SessionStart` / `PreInvocation` / `PostInvocation` / `PreToolUse` / `Stop` 拦截异常调用。
  - 全局熔断与单会话暂停状态原子持久化在 `~/.antigravity-watchdog-mac/state.json`；即使守护进程意外退出，离线锁存依然生效；未熔断且守护进程未启动时自动 fail-open，绝不阻塞正常使用。
- **三路融合监控 + macOS 休眠/VPN 友好**：
  1. 全局 Hooks 生命周期事件流（本机 Unix Domain Socket `0600` 权限通信）；
  2. 只读增量解析会话 `transcript.jsonl`（严格隔离 `Malformed function call` 与普通工具报错，防止自注提示自激）；
  3. 对齐 macOS `scutil --proxy` 系统代理的主动 HTTPS/TLS 零额度探针：**仅在有活跃对话执行期间探针**（空闲挂机不测外网），并在检测到合盖休眠唤醒（时钟跳变 > 15s）后自动清零失败计数并进入 **45 秒宽限期**，等待 Wi-Fi / VPN 重连，避免合盖断 VPN 误熔断。
- **原生 macOS 菜单栏托盘（~7 MB 内存，无 Dock 图标）**：
  - 纯 Swift + AppKit 编译的 `LSUIElement` 状态栏应用，直连 Unix Socket 轮询（零子进程开销）；
  - 实时显示 **绿 / 黄 / 红 / 灰** 指示灯，一键急停、手动解锁、恢复暂停会话、打开事故快照与日志。
- **单会话行为护栏（Domain C，默认关闭 · 托盘/命令行一键开关，绝不触发全局熔断）**：
  - **大型/长耗时任务免打扰**：与 Windows 原版一致，新安装默认**关闭**单会话轮次/时长/Token/重复工具掐断（仅保留网络故障与 401/403/429 全局熔断）；随时可通过 **菜单栏托盘 → `单任务行为保护 (Domain C)`** 或命令行 `ag-watchdog.mjs behavior on|off` 一键开启/关闭（**关闭时自动放行原暂停会话**）。
  - **重复工具与预算保护（开启后生效）**：`300s` 内同参数工具达到 `10` 次及其倍数（10 / 20 / 30...）时触发 `force_ask` 确认；活跃时长 45 分钟 / 80 轮 / 5000 万 total tokens / 500 万 uncached tokens / 25 分钟无进展仅软暂停该会话并支持 `+50%` 预算恢复。
- **100% 本地独立运行**：零外部 npm 依赖、零遥测上报，无需管理员权限。

---

## 快速上手（macOS 13+）

### 前置条件
- macOS 13 及以上（Apple Silicon / Intel 均可）
- Node.js 18+
- Xcode Command Line Tools（用于编译菜单栏托盘，如未安装可执行 `xcode-select --install`；不需要托盘可加 `--no-tray`）

### 一键安装并启动

```bash
git clone https://github.com/murphylaw233/antigravity-watchdog.git
cd antigravity-watchdog/macos

# 可选：先运行单元测试
npm test

# 一键安装为 Antigravity 全局插件、编译菜单栏托盘并注册 launchd 开机自启
./scripts/install.sh
```

> 安装脚本会自动将插件安装到 `~/.gemini/config/plugins/antigravity-watchdog-mac/`，编译原生托盘 `AntigravityWatchdogTray.app`，并注册两条用户级 `LaunchAgents`（守护进程 + 菜单栏托盘）。
>
> - 如希望就地运行而不复制文件，可加 `--no-copy`；
> - 如只需后台守护进程、不需要菜单栏图标，可加 `--no-tray`。

---

## 日常使用与常用命令

### 1. 菜单栏托盘（推荐）
- **指示灯状态**：
  - 🟢 **绿灯（NORMAL）**：正常防护中
  - 🟡 **黄灯（DEGRADED）**：检测到首次网络波动，观察期中
  - 🔴 **红灯（TRIPPED）**：已触发全局熔断锁定
  - ⚪ **灰灯（OFFLINE）**：后台守护进程未运行
- **常用操作**（点击顶部菜单栏图标）：
  - **单任务行为保护 (Domain C)**：一键勾选开启/关闭（关闭自动放行暂停会话）
  - **紧急停止全部 Agent...**：带确认弹窗，立即全局熔断（守护离线也生效）
  - **手动解锁并恢复监控...**：确认网络/VPN/账号正常后手动解除锁定（**网络恢复后绝不自动解锁**）
  - **恢复全部暂停会话 (+50% 预算)**：有被 Domain C 软暂停的会话时自动出现

### 2. 命令行操作

```bash
WD=~/.gemini/config/plugins/antigravity-watchdog-mac/bin/ag-watchdog.mjs

# 查看守护进程与保护状态
node "$WD" status

# 开关或查看单会话行为保护 (Domain C)
node "$WD" behavior status
node "$WD" behavior off
node "$WD" behavior on

# 手动急停 / 手动解锁
node "$WD" trip "手动排查"
node "$WD" unlock

# 恢复被 Domain C 暂停的会话（默认追加 +50% 预算，加 --no-extra 不追加）
node "$WD" resume --all

# 手动测试一次代理对齐的连通性探针
node "$WD" test-probe
```

### 3. 卸载

```bash
# 卸载服务与插件（保留 ~/.antigravity-watchdog-mac 日志与事故快照）
./scripts/uninstall.sh

# 彻底卸载并删除全部配置、日志与事故快照
./scripts/uninstall.sh --remove-data
```

---

## 触发阈值（默认值，可在 `~/.antigravity-watchdog-mac/config.json` 调整）

| 保护域 | 触发条件 | 动作 |
| :--- | :--- | :--- |
| **Domain A · 网络熔断** | `120s` 内 `>= 2` 次独立网络故障（支持 `attempt N` 重试递增与活跃期间连续 3 次探针失败旁路） | Hook 全局锁存，必须手动解锁 |
| **Domain A · 连续故障** | `300s` 内 `>= 3` 次连续网络故障（期间无 `SUCCESS_TURN`） | 同上 |
| **Domain A · 休眠/VPN 宽限** | 空闲时跳过主动探针（`onlyWhenActive: true`）；系统休眠唤醒（时钟跳变 `> 15s`）清零失败计数并暂停探针 `45s` | 防止合盖断 VPN 误熔断 |
| **Domain A · 自动回血** | 处于 `DEGRADED` 黄灯时连续 `120s` 无故障且至少 1 次 `SUCCESS_TURN` | 自动退回 `NORMAL` 绿灯 |
| **Domain B · 致命错误** | 命中 `401/403` 认证失效或 `429` 额度耗尽 | 零容忍跳过观察期立即全局熔断 |
| **Domain C · 行为护栏（默认关闭，托盘/CLI 一键开关）** | 开启后检测：同指纹工具 `300s` 内达到 `10` 次及其倍数（10 / 20 / 30...）触发 `force_ask`；活跃 `45` 分钟 / `80` 轮 / `5000 万` total tokens / `500 万` uncached tokens / `25` 分钟无进展 | 确认提示或仅软暂停该会话，支持 `+50%` 恢复或关闭自动放行 |

---

## 目录结构

```text
antigravity-watchdog-mac/
├── bin/
│   ├── ag-watchdog.mjs           # 守护进程、IPC 服务与 CLI
│   └── ag-hook.mjs               # Antigravity Hooks 客户端（含离线锁存与 fail-open）
├── lib/
│   ├── behavior.mjs              # Domain C 单会话行为护栏与预算管理
│   ├── breaker.mjs               # Domain A/B 网络与致命错误熔断状态机
│   ├── classifier.mjs            # transcript.jsonl 故障/成功事件分类器
│   ├── config.mjs                # 默认配置与原子持久化
│   ├── ipc.mjs                   # Unix Domain Socket NDJSON 通信
│   ├── notify.mjs                # macOS 原生系统通知
│   ├── probe.mjs                 # 对齐 scutil --proxy 的 HTTPS/TLS 探针
│   ├── state.mjs                 # 状态与事故快照持久化
│   └── tailer.mjs                # transcript.jsonl 只读增量扫描
├── tray/
│   ├── AntigravityWatchdogTray.swift
│   └── AntigravityWatchdogTray.app/Contents/Info.plist
├── scripts/
│   ├── build-tray.sh             # 编译原生 Swift 托盘
│   ├── install.sh                # 一键安装插件与 launchd 服务
│   └── uninstall.sh              # 一键卸载
├── test/
│   └── watchdog.test.mjs         # Node 内置测试套件
├── hooks.json
├── plugin.json
├── package.json
├── README.md
└── README.en.md
```

---

## 开源协议

与本仓库共用根目录 [MIT License](../LICENSE)。
