# Antigravity Watchdog

[English Documentation](README.en.md) | [macOS 版本文档](macos/README.md)

> macOS 用户请查看 [macos/README.md](macos/README.md)（纯 Node.js 标准库 + 原生 Swift 菜单栏托盘，一键脚本安装）。

独立运行于 Windows 的 **Google Antigravity 2.0 桌面端** 监控与两级熔断保护系统（纯 Go 零外部运行时依赖）。

当 Antigravity 出现**持续断网、API 重试风暴、认证失效/额度耗尽（401/403/429）或单个 Agent 原地打转**时，Watchdog 会在几十毫秒内自动停住所有运行中的主对话和子 Agent，保存事故快照，**并在网络恢复后保持锁定，必须由用户手动确认解锁**。

---

## 核心特性

- **不杀主进程、不破坏会话库**：不粗暴结束 `Antigravity.exe` / `language_server.exe`，不直接写官方 SQLite / protobuf 会话文件。
- **两级分级刹车**：
  - **第一级（Hook 软熔断 + 全局人工锁）**：极速客户端 `ag-hook.exe`（`<30ms` 冷启动，零 HTTP/WFP/GUI 重依赖）读取受保护状态文件，熔断后立即通过 `PreInvocation`/`PostInvocation`/`PreToolUse` 终止全部对话与子 Agent。
  - **第二级（动态 WFP 硬断网，零残留保证）**：当自动熔断后 2 秒内仍有调用处于 `IN_FLIGHT`（或点击手动急停 0 秒），通过 Windows Filtering Platform (`FWPM_SESSION_FLAG_DYNAMIC`) 阻断 `language_server.exe` 全部外网访问并切断现存非环回 TCP 连接，同时**100% 放行本机回环 (`127.0.0.1` / `::1`)** 保活 UI。进程退出或异常崩溃时，Windows 内核自动清理全部 WFP 规则，绝不会留下“永久断网”残留。
- **四路融合监控，精准区分断网与普通任务失败**：
  1. 全局 Hooks 生命周期事件流（安全命名管道 IPC，`PIPE_REJECT_REMOTE_CLIENTS` + 显式 SDDL）；
  2. 只读增量解析会话 `transcript.jsonl`（严格隔离 `Malformed function call` 与普通工具报错，防止自注提示自激）；
  3. 用户会话代理对齐的主动 HTTPS/TLS 零额度探针（Tray 同会话探测为主 + Service 读取 `HKU\<SID>` WinINET 代理兜底）；
  4. `language_server.exe` 进程路径/父进程防伪校验与 `:443` Socket 抖动检测（捕获单次请求内部无日志卡死）。
- **单会话行为护栏（Domain C，默认关闭 · 一键开关，绝不触发全局断网）**：
  - **大型/长耗时任务免打扰**：新安装默认**关闭**单会话轮次/时长/Token/重复工具掐断（仅保留最核心的网络故障与 401/403/429 全局熔断），避免大型工程被中途误伤；需要防止单个 Agent 死循环时，可随时通过**右键托盘菜单 → `单任务行为保护`** 或命令行 `ag-watchdog.exe behavior on|off` 一键开启/关闭（关闭时自动放行原暂停会话）。
  - **重复工具与预算保护（开启后生效）**：`300s` 内同参数工具达到 `10` 次及其倍数（10 / 20 / 30...）时触发 `force_ask` 弹窗确认与托盘提醒（显示所在项目名、对话最近一句摘要与短编号），支持点击弹窗或托盘「提示与忽略设置」按对话/按工具忽略或静音；活跃时长 45 分钟 / 80 轮 / 5000 万 total tokens / 500 万 uncached tokens 仅软暂停该卡死对话，支持 `+50%` 恢复且避免重复错误刷屏对话。
- **100% 本地独立运行**：纯 Go 编译（`CGO_ENABLED=0`），零遥测上报，不依赖任何外部桥接工具。

---

## 快速上手（Windows 10/11 x64）

### 1. 下载或编译

- **方式 A（推荐）**：从 [GitHub Releases](https://github.com/murphylaw233/antigravity-watchdog/releases) 下载 `antigravity-watchdog-<version>-windows-amd64.zip` 并解压到任意文件夹。
- **方式 B（从源码构建）**：需要 Go 1.23+：
  ```powershell
  powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1
  ```

### 2. 安全自检与安装启用

右键开始菜单打开 **管理员 PowerShell**：

```powershell
# 1) （可选但推荐）使用隔离测试子进程自检 WFP 放行回环 / 阻断外网 / 秒级回收无残留，不触碰真实 Antigravity
.\ag-watchdog.exe verify-wfp

# 2) 一键安装（自动复制可执行文件到 C:\Program Files\AntigravityWatchdog\，
#    配置 ProgramData 受保护目录 ACL，安全合并 ~/.gemini/config/hooks.json，
#    并注册开机自启 Windows 服务与托盘任务）
.\ag-watchdog.exe install

# 3) （仅首次安装后立即显示右下角托盘图标；下次登录会自动启动）
Start-Process "C:\Program Files\AntigravityWatchdog\ag-watchdog.exe" -ArgumentList "tray"
```

> 若从源码仓库 `bin\` 目录运行 `.\bin\ag-watchdog.exe install`，同样会自动将两个程序安全安装到 `C:\Program Files\AntigravityWatchdog\`，之后删除下载/构建临时文件夹也不受影响。（若希望就地运行而不复制文件，可加 `--no-copy`。）

### 3. 日常使用与解除熔断

- **托盘指示灯**：**绿** = 正常防护中；**黄** = 检测到首次网络波动正在观察；**红** = 已触发全局熔断锁定。
- **手动急停**：右键托盘图标 → `紧急停止全部 Agent`（或在终端执行 `ag-watchdog.exe trip`）。
- **解除熔断**：确认网络/账号正常后，右键红色托盘图标 → `手动解锁并恢复监控...` → 确认弹窗（或在管理员终端执行 `ag-watchdog.exe unlock`）。**网络恢复后绝不会自动解锁。**
- **卸载**：
  ```powershell
  # 保留日志与事故快照卸载
  C:\Program Files\AntigravityWatchdog\ag-watchdog.exe uninstall

  # 彻底卸载并删除 C:\ProgramData\AntigravityWatchdog
  C:\Program Files\AntigravityWatchdog\ag-watchdog.exe uninstall --remove-data
  ```

---

## 触发阈值（默认值，可在 `config.json` 调整）

| 保护域 | 触发条件 | 动作 |
| :--- | :--- | :--- |
| **Domain A · 网络熔断** | `120s` 内 `>= 2` 次独立网络故障（支持 `attempt N` 重试递增与连续 3 次探针失败旁路） | Hook 全局锁存；2s 内仍在途则拉起 WFP 硬断网 |
| **Domain A · 连续故障** | `300s` 内 `>= 3` 次连续网络故障（期间无 `SUCCESS_TURN`） | 同上 |
| **Domain A · 自动回血** | 处于 `DEGRADED` 黄灯时连续 `120s` 无故障且至少 1 次 `SUCCESS_TURN` | 自动退回 `NORMAL` 绿灯 |
| **Domain B · 致命错误** | 命中 401/403 认证失效或 429 额度耗尽 | 零容忍跳过观察期立即全局熔断 |
| **Domain C · 行为护栏（默认关闭，托盘一键开关）** | 开启后检测：同指纹工具重复（300s 内每 10 次提示）、活跃 25 分钟无进展、预算达到 100% | 确认提示或仅软暂停该会话（不刷屏），支持托盘 `+50%` 恢复或一键关闭 |

---

## 安全与 SmartScreen 提示

- 本程序完全开源、离线编译，不包含任何遥测、远程控制或账号上传逻辑。
- 由于开源发布的 `.exe` 未使用商业 EV 代码签名证书且调用了 Windows 防火墙 API，首次运行可能遇到 Windows SmartScreen 提示，您可以随时查看 [GitHub Actions 构建工作流](.github/workflows/ci-release.yml) 核对发布包 SHA-256，或直接通过 `scripts/build.ps1` 本地从源码编译。

## 开源协议

[MIT License](LICENSE)
