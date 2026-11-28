# Antigravity 运行监控与熔断保护系统（Antigravity Watchdog）架构设计文档

- **文档版本**：v1.0（设计定稿待评审）
- **日期**：2026-11-24
- **项目目录**：`D:\开发\AI工具\antigravity-watchdog\`
- **目标平台**：Windows 10/11 (x64)，Google Antigravity 2.0 桌面端

---

## 一、立项意图、目标与边界（Intent, Goals, Non-Goals, Anti-Goals）

### 1.1 立项意图与背景
在使用 Google Antigravity 2.0 桌面端进行自主开发时，存在两类高风险额度消耗场景：
1. **持续网络异常 / 服务端不可用下的重试风暴**：上游代理抖动、节点断连或服务端 `503 UNAVAILABLE` 时，后端持续重连并反复重试，在短时间内耗尽 5 小时滑动窗口额度而无任何有效产出。
2. **Agent 过度探索与无效循环**：单个任务长期无实质进展、反复执行相同工具调用，或长时间占用过多时间与 Token 预算。

**核心评价标准**：本系统不追求花哨的监控面板，唯一核心指标是——**当 Antigravity 真正发生异常时，保护机制能否在数秒内及时、可靠、不遗漏地踩下刹车，并在用户手动确认前绝对禁止自动恢复。**

### 1.2 设计目标（Goals）
1. **全范围覆盖桌面端所有会话**：同时覆盖 Antigravity 2.0 桌面端的所有并发主对话、子代理（Subagents）及内置定时任务。
2. **精准异常分类与防误伤**：严格区分“短暂网络波动”与“持续性网络故障”、“致命认证/额度耗尽”、“Agent 过度探索”以及“普通工具执行失败（如单测报错、文件不存在）”。
3. **无损两级分级刹车**：在**不关闭 Antigravity IDE 窗口、不强杀进程、不修改内部数据库/项目文件**的前提下，通过官方 Hooks 软熔断与 WFP 动态进程断网闸门彻底阻断模型请求与外网重连。
4. **严格人工锁存（Manual-Unlock-Only Latch）**：一旦触发全局熔断（网络故障、认证失效、额度耗尽或手动紧急停止），即使网络随后恢复，系统也绝不自动恢复任务，必须由用户在托盘端或 CLI 显式确认解锁。
5. **完整事故取证与审计**：每次异常预警或熔断均持久化保存时间、持续时长、触发信号、相关会话状态、活跃会话 ID 与恢复指引。
6. **手动紧急停止**：支持从系统托盘与命令行一键立即刹停所有在途与待发任务。
7. **彻底独立运行**：不以 Antigravity `sidecar` 或 `MCP Server` 形态寄生运行，与 Antigravity 进程生命周期解耦，即使 Antigravity 卡死、崩溃或重启，监控状态机与锁存仍独立存续。

### 1.3 非目标（Non-Goals）
- **独立于 `ai-collab-hub`**：不依赖 Gemini-Codex 协作桥接系统，不承担 Agent 编排、文件访问代理或 Codex 管理功能。
- **仅面向桌面端**：当前仅针对 Windows Antigravity 2.0 桌面端（`Antigravity.exe` + `language_server.exe`）；暂不兼容旧版 VS Code 形态的 Antigravity IDE 或独立 `agy` CLI（仅在配置路径结构上保持可扩展预留）。
- **不逆向或探测未公开内部接口**：不注入 DLL、不抓包解密 HTTPS（MITM）、不逆向 Electron ↔ `language_server.exe` 内部私有 RPC 协议。
- **不写入任何 Antigravity 内部存储**：严禁修改 `conversation_summaries.db`（SQLite）、`conversations/*.pb`（Protobuf）或会话 `transcript.jsonl`。

### 1.4 反目标（Anti-Goals）
下列情况一旦发生即视为设计失败：
- **残留永久断网**：监控程序崩溃或异常退出后，防火墙/WFP 规则残留，导致 Antigravity 永久无法联网。
- **Hook 阻塞卡顿**：正常编码期间因 Hook 执行过慢或超时，拖慢 Antigravity 每一步交互。
- **误杀普通任务失败**：编译错误、单测失败、模型格式重试（`Malformed function call`）被误判为网络熔断。
- **局部分支漏停**：只停掉了前台焦点对话，后台子 Agent 仍在偷偷联网烧额度。
- **破坏会话状态**：因粗暴杀进程或改写数据库导致侧边栏对话历史丢失或工作区文件损坏。

---

## 二、本机实证环境与前置约束（Verified Environment & Empirical Findings）

本设计基于对目标 Windows 主机的实测核查（不依赖未经验证的假设）：

1. **客户端进程拓扑**
   - 运行形态为 **Antigravity 2.0 桌面应用（实测 v2.34.0）**：
     - UI 壳进程：`C:\Users\murph\AppData\Local\Programs\antigravity\Antigravity.exe`（Electron 多进程架构）。
     - 唯一后端执行引擎：`C:\Users\murph\AppData\Local\Programs\antigravity\resources\bin\language_server.exe`（约 207 MB Go 二进制，作为 `Antigravity.exe` 的直接子进程运行，承载所有会话状态持久化、工具调用调度与云端模型请求）。
   - 本机未安装 `agy` CLI，亦未安装旧版独立 Antigravity IDE。

2. **网络拓扑实证（Fake-IP TUN 模式）**
   - 实测 `language_server.exe` 的全部外部 `443` 连接均为 `198.18.0.1 -> 198.18.0.x:443`（即本地代理软件的 Fake-IP TUN 虚拟网卡模式）。
   - **关键推论**：在 Fake-IP TUN 下，即使上游代理节点已断连或不可达，本地 TCP 握手仍会瞬间返回 `Established`，故障只会在 TLS 握手或流式读取阶段表现为挂起、超时或连接重置。因此**不能仅凭本机 TCP 连接状态判网**，必须结合**主动上游 HTTPS/TLS 探针**与**在途静默/连接抖动检测**。

3. **日志与会话存储实证（替代人工断网验证）**
   - `C:\Users\murph\AppData\Roaming\Antigravity\logs\language_server.log` 在常规活跃运行期间**实测为 0 字节**（且每次重启会被截断清空）；`main.log` 仅记录 Electron 壳层启动、自动更新和 WSL 状态，**两者均不能作为主监控源**。
   - 真实故障与用量记录实时落在各会话的 `C:\Users\murph\.gemini\antigravity\brain\<conversation-id>\.system_generated\logs\transcript.jsonl`（与用户已安装的 `ccusage antigravity` 同源体系）：
     - 从历史会话中直接捕获到 25 条 `ERROR_MESSAGE` 样本：
       - **503 重试风暴**：`{"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"API error (attempt 1..6): UNAVAILABLE (code 503): No capacity available for model ... on the server"}`（实测呈现 `6s → 9s → 18s → 21s → 56s` 退避重试，甚至 8 分钟内连续出现两轮 5 次风暴）；
       - **流中断**：`{"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"The stream was interrupted. Please continue the task you were working on."}`；
       - **普通工具错误**（明确排除）：`{"source":"MODEL","type":"GENERIC","status":"ERROR","content":"...Encountered error in step execution: file does not exist"}`；
       - **模型格式错误**（明确排除）：`Your previous response contained an improperly formatted function call: Malformed function call...`。
     - `PLANNER_RESPONSE` 行均为**顶层 JSON 字段**（无嵌套 wrapper），实测包含 `step_index`、`source`、`type`、`status`、`created_at`、`model`、`input_tokens`、`output_tokens`、`cache_read_tokens` 及 `tool_calls`，可直接用于只读步骤追踪与资源预算统计。

4. **全局 Hooks 实证（Verification 1 结果）**
   - 全局配置 `C:\Users\murph\.gemini\config\hooks.json` 在 Antigravity 2.0 桌面端 v2.34.0 上**支持热加载，无需重启应用**，即时生效于全部运行中的主对话及新派生子 Agent。
   - **已验证可用事件**：`SessionStart`、`PreInvocation`、`PreToolUse`、`PostInvocation`、`Stop`（其中 `SessionStart`/`PreInvocation`/`PostInvocation`/`Stop` 必须使用扁平 handler 数组；`PreToolUse` 使用 `matcher` + `hooks` 嵌套结构）。
   - **关键限制（实测修正）**：
     - `PostToolUse` 在 `read_file` 上**未触发** —— 系统不得依赖 `PostToolUse` 推进关键状态机（如清除 `IN_FLIGHT` 或统计成功）。
     - 子 Agent 的 `lastUserInput` 字段为空字符串 `""`，但 `conversationId` 与 `transcriptPath` 在所有 Hook 事件中稳定存在 —— 一切会话索引必须以 `conversationId` 与 `transcriptPath` 为准。
     - `PreInvocation` 返回 `{"injectSteps":[{"errorMessage":{"userMessage":"..."}}],"terminationBehavior":"terminate"}` 已被实测证实可在发起模型请求前干净中止执行，在会话中写入标准 `ERROR_MESSAGE` 并触发 `Stop(terminationReason="TERMINAL_CUSTOM_HOOK")`，**不破坏任何数据库或会话文件**。
     - `PreToolUse` 返回 `{}` 时完全透传，不干扰 Antigravity 原生权限审批弹窗。

5. **构建工具链前置条件**
   - 宿主开发机目前安装有 `Node.js v24.18.0` 与 `PowerShell 5.1`，尚未安装 Go 编译器。正式进入实现阶段前需在开发机安装 **Go 1.23+（Windows amd64）**；编译完成后运行时产物为纯原生单文件 `.exe`，**无任何外部运行时依赖**。

---

## 三、备选方案与已确认的技术选型（Approaches & Confirmed Choices）

### 3.1 刹车机制方案对比（已确认：方案 A）

| 方案 | 核心机制 | UI 保活 | 全会话/子 Agent 覆盖 | 数据/DB 风险 | 权限要求 | 结论 |
| :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| **方案 A（已选定）** | 全局 `hooks.json` 软熔断与人工锁存 + **WFP 动态进程非环回断网闸门**（`FWPM_SESSION_FLAG_DYNAMIC` + `SetTcpEntry`） | 是 | **是（100% 覆盖）** | **零风险**（不杀进程，不碰数据库，环回 UI 通信不断） | 需本地管理员 / Windows 服务权限 | **采用** |
| **方案 B** | 全局 `hooks.json` + 强杀 `language_server.exe` | 是 | 是 | **低~中风险**（强杀正写盘的 Go 后端可能打断 SQLite/PB 落盘） | 无需管理员 | 弃用 |
| **方案 C** | UI Automation 点击 Stop 按钮 / 发送 `Esc` | 是 | **否**（漏后台/子 Agent，锁屏/最小化失效） | 零风险 | 无需管理员 | 弃用 |

### 3.2 工程技术栈选型（已确认：Go 双二进制）

- **Go 双二进制架构（已选定）**：
  - `ag-watchdog.exe`（多模式主体：Windows Service / 托盘客户端 / CLI / 安装卸载器）
  - `ag-hook.exe`（极简 Hook 客户端：无 GUI/WFP 依赖，冷启动 `<15ms`，专注极速读写锁存状态与向守护进程上送事件）
- **选型理由**：相比 Node.js + .NET/原生模块的混合方案，Go 编译为纯原生 Windows PE 二进制，既能以最低延迟响应 `hooks.json` 同步调用，又能直接调用 `fwpuclnt.dll`（WFP）、`iphlpapi.dll`（TCP 表与 TCB 切断）和 `advapi32.dll`（Windows Service / ACL），且不依赖任何外部运行时。

---

## 四、系统总体架构与权限/部署设计（System Architecture & Deployment）

### 4.1 整体组件拓扑

```mermaid
flowchart TD
    subgraph UserSession["交互用户桌面会话 (Session 1+)"]
        AG["Antigravity.exe (Electron UI)"]
        LS["language_server.exe (Go 后端引擎)"]
        Hook["ag-hook.exe (极速 Hook 客户端)"]
        Tray["ag-watchdog.exe tray (托盘 / Toast / 主探测端)"]
        AG <-->|"本地环回 IPC (127.0.0.1)"| LS
        LS -->|"stdin/stdout JSON (3s 超时)"| Hook
    end

    subgraph SharedData["C:\ProgramData\AntigravityWatchdog (受控 ACL)"]
        Cfg["config.json (策略阈值与用户路径)"]
        State["state.json (原子锁存状态)"]
        Inc["incidents/*.json (事故快照)"]
        Log["logs/watchdog.log"]
    end

    subgraph ServiceSession["Windows 服务会话 (Session 0, LocalSystem)"]
        Svc["ag-watchdog.exe service (核心监控与状态机)"]
        ProbeFallback["兜底 HTTPS/TLS 探针 (Tray 离线时启用)"]
        Tailer["transcript.jsonl 只读增量追踪器"]
        WFP["WFP 动态闸门 & SetTcpEntry 切断器"]
    end

    Kernel["Windows 内核 BFE / WFP 与 TCP/IP 协议栈"]
    TUN["Fake-IP TUN / 用户代理 -> 云端 API"]

    Hook -->|"只读 <1ms 判定锁存"| State
    Hook <-->|"Named Pipe (300ms 超时)"| Svc
    Tray <-->|"Named Pipe (状态/解锁/急停/探测上报)"| Svc
    Svc -->|"原子写 (MoveFileExW)"| State
    Svc --> Inc
    Svc --> Log
    Tailer -->|"FILE_SHARE_READ/WRITE 只读"| LS
    Tray -->|"优先同会话 HEAD 探活"| TUN
    ProbeFallback -->|"Tray 离线时读取 HKU 代理探活"| TUN
    WFP -->|"FWPM_SESSION_FLAG_DYNAMIC + SetTcpEntry"| Kernel
    LS -->|"允许 127.0.0.1; 熔断时阻断外部连接"| Kernel
    Kernel --> TUN
```

### 4.2 进程角色与运行模式设计

#### 1. `ag-watchdog.exe`（多模式单二进制）
通过子命令区分职责，便于维护与单包分发：
- `ag-watchdog.exe service`：运行于 **Session 0（`LocalSystem`）** 的无界面 Windows 服务（服务名 `AntigravityWatchdog`），自启动运行。负责四路信号采集、三域状态机、原子更新 `state.json`、生成事故快照、操控 WFP 动态断网闸门与 `SetTcpEntry`、以及托管命名管道服务端。
- `ag-watchdog.exe tray`：运行于 **Session 1+ 当前用户桌面** 的轻量交互端（随用户登录自启）。负责渲染绿/黄/红三态系统托盘图标、展示当前拦截/预警详情、弹出 Windows Toast 通知、提供一键急停和“二次确认”手动解锁入口，所有控制指令通过命名管道发往 Service。
- `ag-watchdog.exe run`：单进程桌面直跑模式（需以管理员权限启动，将 Service 引擎与 Tray UI 合并在同一进程中），用于开发调试或用户不希望注册系统服务时的便携运行。
- `ag-watchdog.exe install` / `uninstall`：提权安装/卸载器：
  - 探测并记录当前交互用户的 `USERPROFILE`（如 `C:\Users\murph`）及用户 SID；
  - 初始化 `C:\ProgramData\AntigravityWatchdog\` 目录及安全 ACL，生成默认 `config.json` 与 `NORMAL` 态 `state.json`；
  - **安全合并**（而非覆盖）`C:\Users\<user>\.gemini\config\hooks.json`，仅写入/更新顶层键 `"antigravity-watchdog"`；卸载时仅删除该键并保留用户其他 Hook 配置（若为空对象则可选择保留 `{}`）；
  - 注册并启动 Windows 服务与用户登录托盘任务。
- `ag-watchdog.exe status | trip | unlock | verify-wfp`：命令行运维与紧急控制命令（`trip`/`unlock` 需管理员或经 ACL 授权的本地调用）。

#### 2. `ag-hook.exe`（专用极速 Hook 客户端）
- **严禁引入 GUI、托盘、HTTP 客户端或 WFP 依赖**，保证二进制极小、冷启动 `<15ms`。
- 每次 Hook 触发仅执行：读取 `stdin` → 读取 `C:\ProgramData\AntigravityWatchdog\state.json` → （带 300ms 超时）通过命名管道上报事件并获取行为拦截指令 → 输出 JSON 至 `stdout` 并退出 `0`。

### 4.3 Session 0 隔离与跨权限安全边界（关键设计决策）
Windows 服务运行在 `LocalSystem`（Session 0），而 `Antigravity.exe`、`language_server.exe` 与 `tray` 运行在交互用户会话（Session 1+）。必须明确解决以下隔离问题：
1. **路径显式配置（禁止依赖服务的 `%USERPROFILE%`）**：`LocalSystem` 下的 `%USERPROFILE%` 指向系统目录而非用户目录。`install` 时将真实用户的 `gemini_root`（如 `C:\Users\murph\.gemini`）和 `antigravity_exe_hint` 写入 `C:\ProgramData\AntigravityWatchdog\config.json`。
2. **共享状态目录 ACL**：`C:\ProgramData\AntigravityWatchdog\` 仅授予 `SYSTEM` 与 `Administrators` **完全控制权**；仅授予安装用户对 `state.json`、`incidents\`、`logs\` 的**只读权限**，防止普通进程篡改锁存状态。
3. **命名管道安全**：`\\.\pipe\AntigravityWatchdog` 创建时强制启用 `PIPE_REJECT_REMOTE_CLIENTS`，并通过显式 SDDL 安全描述符仅允许 `SYSTEM`、`Administrators` 与安装时记录的特定用户 SID 连接。
4. **原子状态持久化**：更新 `state.json` 时先写入同目录 `state.json.tmp` 并 `FlushFileBuffers`，再调用 Windows `MoveFileExW(..., MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)` 原子替换，确保 `ag-hook.exe` 并发读取时绝不会读到半截 JSON。
5. **Session 0 与用户态代理/TUN 路由对齐**：`LocalSystem` 默认无法读取交互用户的 `HKCU` WinINET 代理或用户级环境变量，且部分代理工具的 TUN 驱动可能对系统服务流量做分流。因此主动 HTTPS 探针采用**“用户态 Tray 代理执行为主 + Session 0 读取 `HKU\<user_sid>` 兜底”**策略（详见 5.3 节），确保探针与 `language_server.exe` 走完全一致的网络出口。

---

## 五、四路融合检测引擎与错误分类规范（Multi-Signal Detection & Classification）

单一观测源均存在盲区，本系统采用四路正交信号融合：

### 5.1 通道 1：全局 Hooks 事件流（`ag-hook.exe`）

#### 1. 精确 `hooks.json` 结构与合并规范
`install` 命令在 `C:\Users\<user>\.gemini\config\hooks.json` 中合并写入顶层命名空间键 `"antigravity-watchdog"`（官方 `hooks.json` 以顶层具名 hook 块组织多个插件/规则，内含 `enabled` 与各事件数组；`timeout` 单位为**秒**，已于本机 Verification 1 实测热加载生效）。*明确不注册 `PostToolUse`*（已实测部分工具不触发）。精确片段如下：

```json
{
  "antigravity-watchdog": {
    "enabled": true,
    "SessionStart": [
      { "type": "command", "command": "\"C:\\Program Files\\AntigravityWatchdog\\ag-hook.exe\"", "timeout": 3 }
    ],
    "PreInvocation": [
      { "type": "command", "command": "\"C:\\Program Files\\AntigravityWatchdog\\ag-hook.exe\"", "timeout": 3 }
    ],
    "PostInvocation": [
      { "type": "command", "command": "\"C:\\Program Files\\AntigravityWatchdog\\ag-hook.exe\"", "timeout": 3 }
    ],
    "PreToolUse": [
      {
        "matcher": "*",
        "hooks": [
          { "type": "command", "command": "\"C:\\Program Files\\AntigravityWatchdog\\ag-hook.exe\"", "timeout": 3 }
        ]
      }
    ],
    "Stop": [
      { "type": "command", "command": "\"C:\\Program Files\\AntigravityWatchdog\\ag-hook.exe\"", "timeout": 3 }
    ]
  }
}
```

#### 2. `ag-hook.exe` `stdin` 载荷契约（camelCase，无需 CLI 事件参数）
Antigravity 在所有 Hook 事件的 `stdin` JSON 中均注入 `hookEventName` 与公共上下文，无需在 `hooks.json` 中额外传参：
- **公共字段**：`hookEventName`（`"SessionStart" | "PreInvocation" | "PostInvocation" | "PreToolUse" | "Stop"`）、`conversationId`、`transcriptPath`、`workspacePaths`、`modelName`、`lastUserInput`、`cwd`。
- **`PreInvocation` / `PostInvocation`**：`invocationNum`、`initialNumSteps`。
- **`PreToolUse`**：`stepIdx`、`toolCall: { "id": "...", "name": "...", "args": { ... } }`（其中 `args` 为 JSON 对象，用于生成规范化工具指纹与实质进展判定）。
- **`Stop`**：`executionNum`、`terminationReason`、`error`、`fullyIdle`、`continuationActive`。

#### 3. `ag-hook.exe` 精确决策契约
1. 任何情况下解析失败或内部错误，若 `state.json` 非 `TRIPPED`，**必须 fail-open 返回 `{}`**，绝不因监控自身故障卡死 IDE。
2. **全局熔断态（`state.json` 中 `global_state == "TRIPPED"`）**：**最高优先级，不依赖管道在线**：
   - `PreInvocation` / `PostInvocation`：立即返回（注：Verification 1 已实测验证 `PreInvocation` 生效；依据官方 `hooks.md`，`PostInvocation` 同步支持该返回结构，作为与 `PreInvocation` / `PreToolUse` 并行的纵深防御）：
     ```json
     {
       "injectSteps": [
         {
           "errorMessage": {
             "userMessage": "[Watchdog 已熔断 | ID:<trip_id>] 原因：<reason>。为避免额度损失已中止所有任务；确认网络正常后请在系统托盘或执行 ag-watchdog unlock 手动解锁。"
           }
         }
       ],
       "terminationBehavior": "terminate"
     }
     ```
   - `PreToolUse`：返回 `{"decision":"deny","reason":"[Watchdog 已熔断] 任务已锁定，请手动解锁后再继续。"}`。
   - `SessionStart` / `Stop`：返回 `{}`（仅记录遥测）。
3. **单会话软暂停态（`conversationId` 命中 `state.json` 的 `paused_conversations`）**：
   - `PreInvocation` / `PostInvocation` 返回 `terminationBehavior: "terminate"` + 该会话暂停原因提示；
   - `PreToolUse` 返回 `{"decision":"deny","reason":"该任务已触发单任务保护暂停，请确认后解除。"}`。
4. **正常态（`global_state != "TRIPPED"`）**：
   - 管道在 `300ms` 内返回 `force_ask` 指令（仅针对重复工具调用硬阈值）时，`PreToolUse` 返回 `{"decision":"force_ask","reason":"[Watchdog] 检测到短时间内多次重复相同工具调用，请确认是否继续。"}`。
   - `PreToolUse` 正常放行与 fail-open 时返回 `{"decision":"allow"}`（实测 Antigravity 2.34 要求 `PreToolUse` 必须包含有效 `decision` 字段，否则会拦截所有工具报错 `tool call denied by pre-tool hook:`；其他同组 Hook 如权限提示/context-mode 仍会独立串联裁决）；`PreInvocation`/`PostInvocation`/`SessionStart`/`Stop` 放行与 fail-open 均返回 `{}`。
5. **在途租约（`IN_FLIGHT` Lease）与活跃时长计时**：
   - 收到 `PreInvocation` 时，将 `conversationId` 标记为 `IN_FLIGHT` 并记录 `in_flight_since`、`transcriptPath` 与单轮起始时间戳；
   - 收到同 `conversationId` 的 `Stop` 时清除 `IN_FLIGHT` 并将该轮活跃耗时累加至该会话的 `active_turn_duration_sec`（涵盖同一 Turn 内 `PreInvocation`/`PostInvocation` 之间的工具执行时间，但**不含** `Stop` 之后等待用户输入的空闲挂机时间）；收到 `PostInvocation` 时更新最近活跃心跳并同步清除无并发 tool 的空窗期标记（若随后立刻进入下一轮 `PreInvocation` 则续接活跃区间）；
   - 为防止极少数未触发 `Stop` 的异常崩溃导致永久挂账，设置租约兜底 TTL（默认 `600s`），单轮计时亦以 TTL 为上限，超时自动降级回收并记录告警。

### 5.2 通道 2：只读增量 `transcript.jsonl` 解析器
- **文件发现**：
  - 主路径：由 Hook 载荷中的 `transcriptPath` 直接注册追踪（零延迟发现新对话与子 Agent）。
  - 兜底扫描：每 `5s` 扫描 `<gemini_root>\antigravity\brain\*\*.system_generated\logs\transcript.jsonl`，纳管最近 `10 分钟`内有写入的活动文件（防止错过 Service 重启前已运行的会话）。
- **安全读取**：使用 Windows `CreateFileW` 配合 `FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE` 只读打开，维护 `(path -> byte_offset)`；若文件末尾无 `\n` 则保留偏移等待完整行；若文件被重建（`size < offset`）则重置偏移为 `0`。
- **精确错误分类规则（与普通任务报错严格隔离）**：

| 分类 | 匹配条件（JSON 字段 + 关键词规则） | 处置去向 |
| :--- | :--- | :--- |
| `SELF_WATCHDOG` | `source == "SYSTEM_SDK"` 且 `error` 以 `[Watchdog` 开头 | **忽略**（防止 Watchdog 自身注入的熔断提示引发自激） |
| `FATAL_AUTH` | `source == "SYSTEM" && type == "ERROR_MESSAGE"` 且命中 `UNAUTHENTICATED\|code 401\|PERMISSION_DENIED\|code 403\|invalid_grant\|token expired\|login required` | **Domain B（零容忍立即全局熔断）** |
| `FATAL_QUOTA` | `source == "SYSTEM" && type == "ERROR_MESSAGE"` 且命中 `RESOURCE_EXHAUSTED\|code 429\|quota\|rate limit exceeded\|usage limit` | **Domain B（零容忍立即全局熔断）** |
| `NETWORK_FAULT` | `source == "SYSTEM" && type == "ERROR_MESSAGE"` 且**不**包含 `Malformed function call\|improperly formatted function call`，且命中 `API error \(attempt \d+\)\|UNAVAILABLE\|code 50[234]\|DEADLINE_EXCEEDED\|The stream was interrupted\|connection reset\|TLS handshake\|i/o timeout\|dial tcp\|broken pipe\|EOF` | **Domain A（网络故障计数器 +1）** |
| `NON_NETWORK_EXCLUDED` | `source == "MODEL" && type == "GENERIC" && status == "ERROR"`（普通工具失败）或 `Malformed function call` | **不计入网络故障**；仅作行为护栏观测参考 |
| `SUCCESS_TURN` | `source == "MODEL" && type == "PLANNER_RESPONSE" && status == "DONE"` | 读取顶层 `step_index`、`model`、`input_tokens`、`output_tokens`、`cache_read_tokens`（其中 `total_tokens = input + output + cache_read`，`uncached_tokens = input + output`）；**重置连续网络故障计数** |

### 5.3 通道 3：活动期主动上游 HTTPS/TLS 探针（零额度消耗）
专门破解 Fake-IP TUN 环境下“本地 TCP 假连通”与“单次模型调用内部静默重试”盲区，同时兼容用户态系统代理（WinINET HKCU）：
- **执行位置与路由一致性**：
  - **主路径（用户态 Tray 在线时）**：由与 `language_server.exe` 同处 Session 1+ 的 `ag-watchdog.exe tray` 执行 HTTPS `HEAD` 探测（天然继承当前用户环境变量、HKCU 代理设置与 TUN 路由），并将探测结果经命名管道实时推送给 Service；
  - **兜底路径（Tray 未连接或被关闭时）**：Session 0 的 Service 主动读取注册表 `HKU\<user_sid>\Software\Microsoft\Windows\CurrentVersion\Internet Settings`（`ProxyEnable`、`ProxyServer`）构造一致的 HTTP 客户端代理配置；若未启用系统代理则直连（穿透 TUN）。
- **自适应频率**：
  - **活动期**（存在 `IN_FLIGHT` 会话，或最近 `60s` 内有过 Hook/Transcript 活动）：每 `8s` 探测一次；
  - **空闲期**：每 `60s` 探测一次（空闲期失败仅更新托盘网络状态图标，**绝不触发熔断**）。
- **探测方法**：向两个可配置目标端点（默认 `https://generativelanguage.googleapis.com` 与 `https://antigravity.google`）并发发起轻量 `HEAD` 请求（单次超时 `6s`，不带 API Key，**消耗 0 Token/额度**）。任一端点完成完整 TLS 握手并收到合法 HTTP 响应（含 `200/301/404` 等）即判为可达；**双端点均超时或 TLS/传输失败**计为 1 次探针失败。
- **Domain A 门控与边沿/持续双触发规则**：
  - **严格门控**：**仅当 `len(in_flight_conversations) > 0` 时**才允许向 Domain A 上报 `NETWORK_FAULT`（60s 冷却期内若 `IN_FLIGHT == 0`，仍按 8s 探测以保持就绪与更新托盘状态，但**不上报故障**）。
  - **边沿 + 持续故障计数**：探针状态从 `healthy -> failing` 首次失败时发射第 1 次 `NETWORK_FAULT(PROBE_EDGE_FAIL)`（使系统进入 `DEGRADED`）；连续失败期间不再每 8s 重复发射，直到连续失败达到 `probe_sustained_fail_count = 3` 次（约 `24~30s` 持续断网且仍有任务 `IN_FLIGHT`）时再发射第 2 次 `NETWORK_FAULT(PROBE_SUSTAINED_FAIL)` 触发熔断；若期间探针恢复（至少 1 次成功）后在 120s 内再次转为失败，则新的 `healthy -> failing` 跳变会再次发射 `PROBE_EDGE_FAIL` 以捕获间歇性闪断。

### 5.4 通道 4：`language_server.exe` 进程与 Socket 遥测（`iphlpapi.dll`）
用于捕获**单次调用内部长时间卡死或高频重连风暴**（此时 `PreInvocation` 已返回、`Stop` 尚未触发、Transcript 尚未落盘）：
- **目标进程绑定**：活动期每 `3s` 枚举名为 `language_server.exe` 的进程，通过 `QueryFullProcessImageNameW` 校验路径位于 Antigravity 安装目录下（且父进程为 `Antigravity.exe`），获取实时 PID 与绝对路径。
- **非环回 Socket 观测**：调用 `GetExtendedTcpTable(TCP_TABLE_OWNER_PID_ALL)` 过滤该 PID 的非 `127.0.0.1` 连接，追踪新建连接速率（通过 `(local_port, remote_ip, remote_port)` 四元组滑动指纹统计）。
- **隐式卡死/重连风暴合成判定**：若同时满足以下条件：
  1. 至少 1 个会话处于 `IN_FLIGHT` 且距离最后一次 Hook 或 Transcript 更新超过 `90s`（可配置）；
  2. 且满足以下任一佐证：(a) 上游探针处于失败状态；或 (b) 30 秒内出现 `>= 4` 次非环回 `:443` 新建/重建连接抖动而无新 Transcript 行落盘；
  则由通道 4 合成发射一次 `NETWORK_FAULT(subtype="INFLIGHT_STALL_OR_CHURN")` 送入 Domain A。

---

## 六、三域解耦状态机与熔断规则（Decoupled State Machines & Thresholds）

系统严格将三类问题拆分为三个**独立状态机域**，互不污染计数器：

```mermaid
stateDiagram-v2
    [*] --> NORMAL: "初始化 / 手动解锁"
    NORMAL --> DEGRADED: "首次网络故障 (允许有限重试)"
    DEGRADED --> NORMAL: "120s 无新故障 且 有成功 PLANNER_RESPONSE"
    DEGRADED --> TRIPPED: "120s 内 >= 2 次网络故障 OR 300s 内连续 3 次网络故障"
    NORMAL --> TRIPPED: "Fatal Auth/Quota (零容忍) OR 手动紧急停止"
    DEGRADED --> TRIPPED: "Fatal Auth/Quota (零容忍) OR 手动紧急停止"
    TRIPPED --> TRIPPED: "网络恢复后保持锁存 (禁止自动恢复)"
    TRIPPED --> [*]: "仅允许用户显式 Unlock 重置回 NORMAL"
```

### 6.1 域 A：网络熔断器（全局生效 · 触发两级刹车）
- **状态集合**：`NORMAL`（绿）、`DEGRADED`（黄，观察期）、`TRIPPED`（红，锁存熔断）。
- **跨通道合并防抖（Cross-Channel Coalescing）**：为防止同一次断网在毫秒级内同时被通道 2（`ERROR_MESSAGE`）、通道 3（`PROBE_EDGE_FAIL`）和通道 4（`INFLIGHT_STALL_OR_CHURN`）重复记账导致“跳过 `DEGRADED` 直接秒断”，Domain A 采用**全局跨通道合并窗口 `fault_coalesce_sec = 10s`**：
  - 任意通道产生 `NETWORK_FAULT` 并计入后，接下来 `10s` 内来自其他通道的并发告警默认合并归属为同一次故障事件，不重复累加计数；
  - **唯一显式旁路规则**：若通道 2 在同一 `conversationId` 上观测到严格递增的 `API error (attempt N)`（例如 `attempt 1` 出现 6 秒后立即出现 `attempt 2`），或通道 3 触发持续断网升级信号 `PROBE_SUSTAINED_FAIL`（连续 3 次探测失败，约 24–30 秒），**绕过 `10s` 合并窗口直接记为一次新故障**，确保真实重试风暴和持续断网必能在阈值内刹停。
- **默认阈值（均可在 `config.json` 调整）**：
  1. **短暂波动容忍**：首次网络故障由 `NORMAL` 进入 `DEGRADED`，允许 Antigravity 进行有限重试（托盘变黄并可选轻提醒）。
  2. **规则 1（短窗二次异常）**：`120 秒` 滑动窗口内发生 `>= 2 次` 独立网络故障事件（例如实测中 `attempt 1` 6 秒后出现 `attempt 2`，或 2 分钟内两次流中断、或探针连续 3 次失败升级）→ **立即 `TRIPPED`**。
  3. **规则 2（中窗连续失败）**：`300 秒`（5 分钟）内发生 `>= 3 次` 连续独立网络故障事件（期间无任何 `SUCCESS_TURN`）→ **立即 `TRIPPED`**。
  4. **自动回血条件**：处于 `DEGRADED` 时，若连续 `120 秒` 无新增网络故障 **且** 期间至少观测到 `1 次` `SUCCESS_TURN` → 自动回退为 `NORMAL`。
  5. **不可自动恢复锁存**：一旦进入 `TRIPPED`，任何网络恢复探测成功**绝对不会**解除 `TRIPPED`，必须用户显式解锁。

### 6.2 域 B：致命认证与额度熔断器（全局生效 · 触发两级刹车）
- 命中 `FATAL_AUTH`（401/403/认证失效）或 `FATAL_QUOTA`（429/额度耗尽）：
- **零容忍**：跳过 `DEGRADED`，**首次命中即触发全局 `TRIPPED`**，同样锁存至用户手动解锁，彻底杜绝无意义重试。

### 6.3 域 C：Agent 行为护栏（单会话软限制 · 绝不触发全局 WFP 断网）
为避免“单个子 Agent 死循环误伤其他正常对话或触发断网”，行为护栏严格按 `conversationId` 隔离，且**只通过 Hook 软控制**，永不拉起 WFP。所有“活跃分钟数”均按**累计活跃 Turn 时长**计算（仅累加 `PreInvocation` 至 `Stop` 之间的执行区间，空闲挂机等待用户输入期间不计时）：

| 保护项 | 默认预警阈值（Toast） | 默认干预阈值（Hook 软刹车） | 恢复与追加机制 |
| :--- | :--- | :--- | :--- |
| **重复相同工具调用**（`PreToolUse` 对 `toolCall.name + 规范化 toolCall.args` 做 SHA-256 指纹） | `60s` 内相同指纹 `>= 3 次` | `120s` 内相同指纹 `>= 5 次` → `PreToolUse` 返回 `force_ask` 弹窗交由用户拍板 | 用户在 IDE 点击允许/拒绝，或 120s 窗口自然滑出 |
| **长时间无有效进展**（有活跃 Turn，但无新增实质性变更类工具调用 `write_file`/`edit_file`/`run_command` 新命令） | 活跃 `> 15 分钟` 且调用 `> 20 轮` | 活跃 `> 25 分钟` 且仍无进展 → 将该 `conversationId` 加入 `paused_conversations`，下一轮 `PreInvocation` 返回 `terminate` | 托盘调用 `resume_conversation` 解除暂停（重置 `no_progress_reset_at`）或开启新会话 |
| **单任务时间与 Token 预算**（全部支持 `0`=关闭 与动态配置；双口径并行统计） | 达到任意预算 `80%`（默认上限：累计活跃 `45 分钟` / `80` 轮调用 / `5000 万` `total_tokens` 含缓存 / `500 万` `uncached_tokens` 不含缓存） | 达到任意启用上限 `100%` → 将该 `conversationId` 加入 `paused_conversations` 并软暂停 | 用户在托盘点击“追加预算并恢复”，通过管道 `resume_conversation` 按 `budget_extend_ratio = 0.5`（+50%）追加上限并持久化至 `state.json` |

---

## 七、两级分级刹车与 WFP 动态断网闸门设计（Two-Stage Braking & WFP）

### 7.1 触发时序与分级升级机制

```text
触发全局 TRIPPED (网络熔断 / 致命错误 / 手动急停)
 │
 ├─[T + 0ms] 第一级刹车（软熔断与全局人工锁存）
 │    1. 原子更新 state.json (global_state = "TRIPPED", trip_id, reason)
 │    2. 所有对话与子 Agent 的下一次 PreInvocation / PostInvocation / PreToolUse 立即返回 terminate / deny
 │    3. 异步落盘事故快照 incidents/<ts>_<trip_id>.json
 │    4. 托盘变红 + 发送 Windows Toast 告警（含原因、影响会话与解锁方式）
 │
 └─[T + 0s (手动急停) 或 T + 2s (自动熔断且仍有任意会话 IN_FLIGHT)] 第二级刹车（WFP 硬断网）
      1. 若仍有 IN_FLIGHT 会话（表明可能正卡在单次调用内部隐式重试循环中）或触发源为手动急停：
      2. 打开 WFP 动态会话 (FWPM_SESSION_FLAG_DYNAMIC)
      3. 注册高优先级 Loopback 放行规则 (127.0.0.0/8, ::1/128, IS_LOOPBACK)
      4. 注册针对 language_server.exe 路径的全面出站拦截规则 (V4 + V6, TCP + UDP)
      5. 遍历并调用 SetTcpEntry(MIB_TCP_STATE_DELETE_TCB) 立即掐断该 PID 所有现存非环回 TCP 连接
      6. language_server.exe 外网请求瞬间报错退出重试循环，UI 壳层保持存活，后续动作被第一级 Hook 锁死
```

### 7.2 WFP 规则设计细节（零残留与 UI 保活保证）
1. **内核自动回收（`FWPM_SESSION_FLAG_DYNAMIC`）**：
   - 调用 `FwpmEngineOpen0` 时必传 `FWPM_SESSION0{Flags: FWPM_SESSION_FLAG_DYNAMIC}`。
   - 只要 `ag-watchdog.exe` 进程关闭句柄、正常退出或**意外崩溃/被杀**，Windows 内核 BFE（Base Filtering Engine）会在毫秒级自动销毁该会话注册的全部 Sublayer 与 Filter，**从内核层根除“防火墙规则残留导致永久断网”的风险**。
2. **双栈（IPv4 + IPv6）与全协议（TCP + UDP/QUIC）阻断**：
   - 在 `FWPM_LAYER_ALE_AUTH_CONNECT_V4` 和 `FWPM_LAYER_ALE_AUTH_CONNECT_V6` 两个层同时挂载同一动态 Sublayer（`FwpmSubLayerAdd0`）：
     - **Filter 1（Weight = 10，`FWP_ACTION_PERMIT`）**：匹配 `FWPM_CONDITION_FLAGS` 包含 `FWP_CONDITION_FLAG_IS_LOOPBACK`，以及目标 IP 为 `127.0.0.0/8`（V4）/ `::1/128`（V6）的连接；
     - **Filter 2（Weight = 5，`FWP_ACTION_BLOCK`）**：通过 `FwpmGetAppIdFromFileName0` 获取当前 `language_server.exe` 的精确 `FWP_BYTE_BLOB`（用完立即 `FwpmFreeMemory0` 释放），匹配 `FWPM_CONDITION_ALE_APP_ID == appIDBlob` 进行阻断。
   - **效果**：Electron `Antigravity.exe` ↔ `language_server.exe` 的本地 `127.0.0.1` IPC **100% 畅通**；而 `language_server.exe` 试图发往 `198.18.0.x:443`（Fake-IP TUN）或任何公网 IP 的新建 TCP/UDP 连接在内核 ALE 层即被无条件拦截。
3. **现存连接瞬断（`SetTcpEntry`）**：
   - WFP `ALE_AUTH_CONNECT` 拦截新建连接，对已处于 `ESTABLISHED` 的长连接需配合 `iphlpapi.dll` 的 `SetTcpEntry`：
   - 枚举 `GetExtendedTcpTable(AF_INET, TCP_TABLE_OWNER_PID_ALL)`，筛选 `dwOwningPid == languageServerPID` 且 `RemoteAddr != 127.0.0.0/8` 且状态为 `ESTABLISHED` / `SYN_SENT` / `SYN_RCVD` 的连接，构造 `MIB_TCPROW{dwState: MIB_TCP_STATE_DELETE_TCB(12), ...}` 调用 `SetTcpEntry` 立即销毁 TCB（在激活 WFP 后的 `0ms`、`200ms`、`500ms` 各扫一次，避免竞态漏网）。
   - *注*：`SetTcpEntry` 仅支持 IPv4，而本机 Fake-IP TUN 外部连接实测全为 IPv4；对于潜在直连 IPv6 场景，WFP V6 Filter 会阻断重连，并在当前连接因无法建新流/保活超时后彻底收口。

### 7.3 服务重启与人工解锁契约
- **服务重启时若 `state.json` 为 `TRIPPED`**：
  - 第一级 Hook 锁存**立即自动延续**（`ag-hook.exe` 照常读取 `state.json` 拦截所有调用）；
  - 第二级 WFP 断网闸门**不在服务冷启动时自动预挂**（除非重新探测到活跃 `IN_FLIGHT` 越权出站连接或用户再点急停），避免静默断网导致排查困难，同时保持“绝对不自动恢复任务”。
- **人工解锁流程（`unlock`）**：
  1. 用户在系统托盘点击“手动解锁”并确认弹窗（或在管理员终端执行 `ag-watchdog.exe unlock`）；
  2. Service 销毁动态 WFP Filter（关闭/重建 WFP 闸门会话句柄，确保 0 拦截规则）；
  3. 清空滑动故障窗口、连续失败计数与各会话 `paused_conversations`（或支持单独解封单个会话）；
  4. 原子写回 `state.json` 为 `NORMAL`，并在 `logs/watchdog.log` 审计记录解锁操作与操作者；
  5. 发送 Toast 通知：“Watchdog 已手动解锁，可重新在 Antigravity 中发起任务”。（*注：已中止的旧对话不会自动续跑，需用户主动发消息确认恢复。*）

---

## 八、数据契约、日志与用户交互（Data Contracts, Logs & UX）

### 8.1 `C:\ProgramData\AntigravityWatchdog\config.json` 核心结构
```json
{
  "version": 1,
  "user_profile": "C:\\Users\\murph",
  "user_sid": "S-1-5-21-...",
  "gemini_root": "C:\\Users\\murph\\.gemini",
  "antigravity_server_exe_name": "language_server.exe",
  "probe": {
    "endpoints": [
      "https://generativelanguage.googleapis.com",
      "https://antigravity.google"
    ],
    "active_interval_sec": 8,
    "idle_interval_sec": 60,
    "timeout_sec": 6
  },
  "network_breaker": {
    "fault_coalesce_sec": 10,
    "probe_sustained_fail_count": 3,
    "short_window_sec": 120,
    "short_window_max_faults": 2,
    "consecutive_window_sec": 300,
    "consecutive_max_faults": 3,
    "heal_quiet_sec": 120,
    "in_flight_stall_sec": 90,
    "socket_churn_window_sec": 30,
    "socket_churn_threshold": 4,
    "wfp_escalation_delay_sec": 2
  },
  "behavior_guard": {
    "enabled": true,
    "repeat_tool_warn_count": 3,
    "repeat_tool_warn_window_sec": 60,
    "repeat_tool_ask_count": 5,
    "repeat_tool_ask_window_sec": 120,
    "no_progress_warn_min": 15,
    "no_progress_pause_min": 25,
    "budget_max_active_min": 45,
    "budget_max_invocations": 80,
    "budget_max_total_tokens": 50000000,
    "budget_max_uncached_tokens": 5000000,
    "budget_extend_ratio": 0.5
  }
}
```

### 8.2 `C:\ProgramData\AntigravityWatchdog\state.json` 核心结构
```json
{
  "schema_version": 1,
  "global_state": "NORMAL",
  "wfp_gate_active": false,
  "trip_id": "",
  "trip_category": "",
  "trip_reason": "",
  "tripped_at": "",
  "in_flight_conversations": {
    "conv-uuid": {
      "started_at": "2026-11-24T08:00:00Z",
      "transcript_path": "..."
    }
  },
  "paused_conversations": {
    "conv-uuid": {
      "reason": "BUDGET_EXCEEDED",
      "paused_at": "2026-11-24T08:30:00Z"
    }
  },
  "conversation_overrides": {
    "conv-uuid": {
      "extra_active_min": 22.5,
      "extra_invocations": 40,
      "extra_total_tokens": 25000000,
      "extra_uncached_tokens": 2500000,
      "no_progress_reset_at": "2026-11-24T08:35:00Z"
    }
  },
  "recent_faults": [],
  "updated_at": "2026-11-24T08:00:00Z"
}
```

### 8.3 事故快照 `C:\ProgramData\AntigravityWatchdog\incidents\<timestamp>_<trip_id>.json`
每次 `TRIPPED` 自动落盘，至少包含：
- `trip_id`、`started_at`（首次 `DEGRADED` 时间）、`tripped_at`（正式熔断时间）、`duration_sec`；
- `category`（`NETWORK_RECURRENCE` / `NETWORK_CONSECUTIVE` / `FATAL_AUTH` / `FATAL_QUOTA` / `MANUAL_EMERGENCY`）；
- `trigger_reason`（人类可读中文摘要 + 原始错误文本）；
- `evidence`（触发窗口内的故障事件序列、探针失败记录、在途静默时长与 TCP 抖动计数）；
- `affected_conversations`（所有活跃/`IN_FLIGHT` 会话 ID、来自 `transcript.jsonl` 顶层 `step_index` 字段的最后步骤号，以及 `transcriptPath`，便于用户逐一人工核查恢复）；
- `actions_taken`（是否执行 Stage 1 Hook 锁存、是否启用 Stage 2 WFP 闸门、切断的 TCP 连接数）；
- `unlocked_at` / `unlock_actor`（解锁后回填审计）。

### 8.4 系统托盘交互草图与命名管道控制契约（Plain-Text UX）
托盘图标颜色直观反映全局状态：**绿 = NORMAL**、**黄 = DEGRADED（网络波动观察中）**、**红 = TRIPPED（已熔断锁定）**。托盘菜单中“解除暂停 / 追加预算”通过命名管道发送 `{"op":"resume_conversation","conversation_id":"<id>","grant_extra_budget":true}` 指令，使 Service 按 `budget_extend_ratio`（默认 `+50%`）追加单会话预算、重置无进展计时并移出 `paused_conversations`。右键菜单结构：
```text
[●] Antigravity Watchdog — 状态: 已熔断 (网络连续故障)
    在途拦截: 已锁定全部会话 | WFP 闸门: 开启
--------------------------------------------------
[!] 紧急停止全部 Agent (立即软熔断 + WFP 断网)
[✓] 手动解锁并恢复监控...          <-- 弹出二次确认对话框
[↺] 解除单会话暂停 (当前: 0 个)      <-- 子菜单列出被 Domain C 暂停的会话
--------------------------------------------------
    网络探针: 不可达 (上次成功: 14:22:10)
    今日监控 Token: 12.4M (只读估算)
--------------------------------------------------
[ ] 打开最近一次事故报告 (.json)
[ ] 打开监控日志目录
[ ] 打开配置文件 (config.json)
```

---

## 九、测试与验证策略（Testing & Verification Strategy）

1. **纯单元测试（无外部副作用）**：
   - **三域状态机测试**：覆盖“单次抖动进 `DEGRADED` 后自动回血”、“120s 内 2 次故障触发 `TRIPPED`”、“300s 内 3 次连续故障触发 `TRIPPED`”、“`FATAL_AUTH`/`FATAL_QUOTA` 0 容忍秒断”、“`TRIPPED` 在探针恢复后仍保持锁存直到显式 `Unlock`”。
   - **错误分类器回放测试**：将本机实证捕获的 25 条历史 `ERROR_MESSAGE` 与普通工具错误脱敏构建测试集，验证 100% 区分 `503 attempt 1..6` / `stream interrupted` 与 `file does not exist` / `Malformed function call` / `SELF_WATCHDOG`。
   - **行为护栏测试**：验证重复工具调用 SHA-256 归一化指纹、无进展计时与预算阈值独立触发且不污染 Domain A。
   - **原子状态文件并发测试**：多 goroutine 并发写 `state.json` 与高频读测试，确保永不出现 JSON 截断或共享锁失败。

2. **独立模块集成测试（不伤及真实 Antigravity）**：
   - **Hook 延迟与契约测试**：基准测试 `ag-hook.exe` 冷启动与管道交互总耗时 `<30ms`；验证守护进程关闭时，正常态 `ag-hook.exe` 始终 fail-open 返回 `{}`，而 `TRIPPED` 态即使守护进程重启中仍 100% 阻断。
   - **WFP 安全自检命令（`ag-watchdog.exe verify-wfp`）**：启动一个临时测试子进程（如 Go 编译的 `wfp-probe-target.exe`）同时连接本地回环端口与外部 `443` 端口；对其施加同一套 WFP 动态规则 + `SetTcpEntry`：
     - 断言回环连接保持畅通；
     - 断言已有外部 TCP 连接瞬间断开且新建外部连接立即失败；
     - 断言关闭 WFP 会话句柄（或强杀测试子控制器）后，外部连接在 1 秒内自动恢复，验证内核零残留保证。

3. **端到端桌面集成验收**：
   - 使用受控子 Agent 演练完整“触发 `TRIPPED` → 新对话/子 Agent 在 `invocationNum: 0` 被零 Token 拦截 → 模拟等待恢复窗口不自动解锁 → 执行 `unlock` 后恢复正常”全闭环。

---

## 十、设计取舍说明与交由实现阶段确定的细节（Calls Made & Left to Builder）

### 10.1 本文档已明确拍板的工程决策（供审阅确认）
1. **Service + Tray 进程拆分模式**：采用 Windows Service（Session 0 `LocalSystem`）承载核心监控与 WFP 闸门，搭配用户态 Tray 客户端，同时提供提权单进程 `run` 模式方便调试。
2. **数据与安全边界路径**：所有运行时配置、状态与事故记录统一存放在 `C:\ProgramData\AntigravityWatchdog\`，通过严格 ACL 与命名管道 SDDL 跨会话通信。
3. **用户态优先的主动探针路由对齐**：主动 HTTPS 探针优先由与 `language_server.exe` 同处 Session 1+ 的 Tray 执行并上送结果；Tray 离线时由 Service 读取 `HKU\<user_sid>` 代理设置兜底，避免 Session 0 路由不一致导致误熔断。
4. **跨通道故障合并与持续探针规则**：采用全局 `fault_coalesce_sec = 10s` 跨通道合并窗口防止单次故障被双通道重复记账，但对严格递增的 `API error (attempt N)` 及 `PROBE_SUSTAINED_FAIL`（在途状态下连续 3 次探针失败）设置显式旁路。
5. **两级刹车升级延迟**：自动网络/致命熔断发生时，若检测到有会话处于 `IN_FLIGHT` 状态，等待可配置的 `wfp_escalation_delay_sec = 2s` 宽限（让正常收尾的调用有机会经由 Stage 1 干净退出），若 2 秒后仍有 `IN_FLIGHT` 则立即激活 Stage 2 WFP 断网闸门；点击“手动紧急停止”则 `0s` 立即激活 WFP。
6. **行为护栏活跃时长口径、双口径 Token 预算与追加规则**：`45 分钟`（仅累计 `PreInvocation` 至 `Stop` 的活跃 Turn 时长，不含空闲等待）/ `80 轮调用` / `5000 万 total_tokens`（含缓存读取）与 `500 万 uncached_tokens`（不含缓存）；`15 分钟预警 / 25 分钟暂停无进展`；`60s 3 次预警 / 120s 5 次 force_ask 重复调用`；托盘点击“追加预算并恢复”默认按 `+50%` 扩展上限并重置无进展计时。
7. **不注册 `PostToolUse`**：基于 Verification 1 实测事实，不将任何关键逻辑绑定到 `PostToolUse`。

### 10.2 刻意留给实现计划（Builder）自行选型的细节
- Go 工程内部包目录划分（`cmd/`、`internal/`）及单二进制构建脚本。
- WFP 封装采用直接调用 `golang.org/x/sys/windows` 定义结构体，还是引入经过生产验证的开源包（如 `inet.af/wf` 或提取其精简实现）。
- 系统托盘与 Windows Toast 通知的具体 Go 封装库（或直接 Win32 `Shell_NotifyIconW` / PowerShell Toast fallback）。
- 本地日志文件滚动切分参数（如单文件大小与保留天数）及 `config.json` 热重载触发方式。
