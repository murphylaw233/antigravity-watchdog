# Antigravity Watchdog Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 构建一套独立运行的 Windows 10/11 纯 Go 监控与两级熔断保护系统（`ag-watchdog.exe` + `ag-hook.exe`），在 Antigravity 2.0 桌面端发生持续网络故障、重试风暴、致命认证/额度错误或 Agent 过度探索时可靠踩下刹车并严格保持人工解锁锁存。

**Architecture:** 采用 Session 0 Windows Service（`LocalSystem`）承载四路融合检测引擎、三域解耦状态机、事故快照与 WFP 动态进程断网闸门；Session 1+ 用户态 `tray` 客户端提供托盘状态/Toast/手动解锁/紧急停止并优先代为执行与 `language_server.exe` 同代理路由的 HTTPS 探针；极速 `ag-hook.exe`（`<15ms` 冷启动，零 GUI/WFP 依赖）通过只读共享 `state.json` 与 Named Pipe 实现离线不丢锁存且不阻塞日常编码的软熔断。

**Tech Stack:** Go 1.23+（`CGO_ENABLED=0` 纯 Go 编译 `windows/amd64`）、仅引入 `golang.org/x/sys` 与 `github.com/Microsoft/go-winio`，其余（WFP `fwpuclnt.dll`、TCP 表与 `SetTcpEntry` `iphlpapi.dll`、SCM、SDDL/ACL、`Shell_NotifyIconW`、Toast）全部通过纯 Go Win32 系统调用实现。

**Spec:** [2026-11-24-antigravity-watchdog-design.md](file:///D:/开发/AI工具/antigravity-watchdog/docs/superpowers/specs/2026-11-24-antigravity-watchdog-design.md)

## Global Constraints

- 平台与编译：`Windows 10/11 amd64`，全程 `CGO_ENABLED=0`（宿主无 GCC/MinGW）；所有包测试必须通过 `CGO_ENABLED=0 go test -v -count=1 ./...`。
- 目标范围：仅面向 Antigravity 2.0 桌面端（`Antigravity.exe` + `resources\bin\language_server.exe`）；严禁强杀 Antigravity 进程，严禁修改 `conversation_summaries.db`、`conversations/*.pb` 或 `transcript.jsonl`。
- 共享运行目录：`C:\ProgramData\AntigravityWatchdog\`（含 `config.json`、`state.json`、`incidents\`、`logs\watchdog.log`），ACL 限定 `SY` 与 `BA` 完全控制、安装用户 SID 对状态/日志/事故只读。
- 命名管道：`\\.\pipe\AntigravityWatchdog`，强制 `PIPE_REJECT_REMOTE_CLIENTS`（`0x00000008`）与显式 SDDL（仅允许 `SY`、`BA` 及配置记录的 `user_sid`）。
- Hooks 契约：仅合并管理 `C:\Users\<user>\.gemini\config\hooks.json` 顶层键 `"antigravity-watchdog"`；注册 `SessionStart`、`PreInvocation`、`PostInvocation`、`PreToolUse`（`matcher: "*"`）、`Stop`（`timeout: 3` 秒）；禁止注册 `PostToolUse`；`PreToolUse` 正常态永远返回 `{}`（严禁返回 `"allow"`）。
- WFP 硬闸门：必须使用 `FWPM_SESSION_FLAG_DYNAMIC`（`0x00000001`）确保异常退出由内核 BFE 自动清除规则；在 `FWPM_LAYER_ALE_AUTH_CONNECT_V4`（`c38d57d1-05a7-4c33-904f-7fbceee60e82`）与 `FWPM_LAYER_ALE_AUTH_CONNECT_V6`（`4a72393b-319f-44bc-84c3-ba54dcb3b6b4`）同时挂载 Weight `10` Loopback `PERMIT`（`FWPM_CONDITION_FLAGS` `632ce23b-5167-435c-86d7-e903684aa80c` `FWP_CONDITION_FLAG_IS_LOOPBACK=0x1` 及 `FWPM_CONDITION_IP_REMOTE_ADDRESS` `b235ae9a-1d64-49b8-a44c-5ff3d9095045` 覆盖 `127.0.0.0/8` 与 `::1/128`）和 Weight `5` AppID `BLOCK`（`FWPM_CONDITION_ALE_APP_ID` `d78e1e87-8644-4ea5-9437-d809ecefc971`，调用 `FwpmFreeMemory0` 释放 Blob）+ `SetTcpEntry(MIB_TCP_STATE_DELETE_TCB=12)` 于 `0ms`/`200ms`/`500ms` 扫清现存非环回连接。
- Hook 独立性与性能：`ag-hook.exe` 零 GUI/WFP/HTTP 依赖，冷启动+判定 `<30ms`；管道超时 `300ms`；`state.json == TRIPPED` 时即使 Service 离线也必须拦截；`NORMAL` 且 Service 离线时必须 fail-open 返回 `{}`。
- 人工锁存原则：一旦进入 `TRIPPED`，网络恢复探测成功绝对不能自动解除，Service 重启后依然维持 Stage 1 锁存，必须用户显式 `unlock`。

## Review Focus

1. **高并发原子替换或损坏时的 `state.json` 读取鲁棒性**：当 `Service` 高频原子写 `state.json` 或文件被部分损坏/缺失时，`ag-hook.exe` 必须能安全降级（`NORMAL` 缺失返回 `{}`，损坏时记录本地告警而不崩溃卡死 IDE），已在 **Task 1** 与 **Task 4** 绑定并发原子写读及损坏回退测试。
2. **熔断或 `IN_FLIGHT` 期间 `language_server.exe` 发生重启或 PID 变更**：进程重拉后 PID 改变时，通道 4 与 WFP/SetTcpEntry 必须动态重绑新 PID 且基于 `Antigravity.exe` 父进程与安装路径校验防误杀，已在 **Task 5** 与 **Task 6** 绑定路径/父进程校验及规则重绑测试。
3. **`transcript.jsonl` 未换行半行、UTF-8 跨字节或文件被清空重建**：Tailer 绝对不能丢失半行或阻塞在旧偏移上，已在 **Task 2** 绑定 `TestTailerPartialLineAndTruncateReset` 单元测试。
4. **UAC 提权运行 `install` 时解析错管理员账号路径**：高权限进程若误读管理员自身 `USERPROFILE`，会将 `hooks.json` 写错用户目录；要求显式校验 `.gemini` 存在性并支持 `--user-profile` / `--user-sid` 覆盖，已在 **Task 8** 绑定安装路径解析与 `hooks.json` 合并单测。
5. **在途期间 `tray` 断开连接后的探针无缝接管与不重复记账**：`IN_FLIGHT > 0` 时若用户关闭 `tray`，Service 必须自动切回 `HKU\<user_sid>` 代理兜底探针，且跨通道去重状态连续不跳变，已在 **Task 7** 绑定 `TestCoordinatorProbeFallbackWithoutDoubleCount` 集成测试。

---

## File Structure

```text
D:\开发\AI工具\antigravity-watchdog\
├── go.mod
├── go.sum
├── scripts\
│   └── build.ps1                          # 编译 bin\ag-watchdog.exe 与 bin\ag-hook.exe (CGO_ENABLED=0)
├── cmd\
│   ├── ag-hook\main.go                    # 极速 Hook 客户端入口（仅依赖 state/ipc/hookclient）
│   └── ag-watchdog\main.go                # 多模式入口: service / tray / run / install / uninstall / status / trip / unlock / verify-wfp
└── internal\
    ├── config\config.go                   # config.json 结构定义、默认值、校验与加载
    ├── config\config_test.go
    ├── state\state.go                     # state.json 结构、原子落盘 (MoveFileExW) 与共享只读加载
    ├── state\incident.go                  # 事故快照写入与 unlock 审计回填
    ├── state\state_test.go
    ├── transcript\classifier.go           # 6 类日志/错误分类器与 PLANNER_RESPONSE 顶层字段解析
    ├── transcript\tailer.go               # FILE_SHARE_READ|WRITE|DELETE 增量读取与 5s brain 目录扫描
    ├── transcript\transcript_test.go
    ├── engine\breaker.go                  # Domain A（网络）与 Domain B（致命 Auth/Quota）状态机
    ├── engine\behavior.go                 # Domain C（重复工具 SHA-256、活跃 Turn 时长、无进展、双口径预算）
    ├── engine\coordinator.go              # 四通道编排、IN_FLIGHT 租约 TTL、分级升级 WFP、Unlock/Resume
    ├── engine\breaker_test.go
    ├── engine\behavior_test.go
    ├── engine\coordinator_test.go
    ├── ipc\protocol.go                    # 命名管道请求/响应 JSON 契约（HookEvent/ControlCmd/ProbeReport）
    ├── ipc\pipe_windows.go                # go-winio 服务端/客户端，PIPE_REJECT_REMOTE_CLIENTS + SDDL
    ├── ipc\ipc_test.go
    ├── hookclient\handler.go              # ag-hook.exe 核心决策逻辑与 <30ms 契约实现
    ├── hookclient\handler_test.go
    ├── probe\probe.go                     # 双端点并发 HEAD 6s 超时、边沿+持续 3 次失败状态机
    ├── probe\wininet_windows.go           # 从 HKU\<user_sid> 读取 ProxyEnable/ProxyServer 兜底
    ├── probe\probe_test.go
    ├── procnet\proc_windows.go            # 枚举 language_server.exe（校验路径与父进程 Antigravity.exe）
    ├── procnet\tcp_windows.go             # GetExtendedTcpTable 非环回连接、443 抖动计数、SetTcpEntry DELETE_TCB
    ├── procnet\procnet_test.go
    ├── wfp\guids.go                       # WFP Layer/Condition/Sublayer GUID 与 Win32 常量定义
    ├── wfp\gate_windows.go                # fwpuclnt.dll 动态加载、Dynamic Session、V4+V6 规则与 0/200/500ms 切断
    ├── wfp\verify_windows.go              # ag-watchdog verify-wfp 安全自检目标与验证器
    ├── wfp\wfp_test.go
    ├── install\hooks_json.go              # 安全合并/剥离 hooks.json 中 "antigravity-watchdog" 键
    ├── install\acl_windows.go             # ProgramData 目录与文件 SDDL/ACL 设置、当前用户 SID 解析
    ├── install\service_windows.go         # SCM Windows Service 与用户登录 Tray 计划任务注册/卸载
    ├── install\install_test.go
    └── ui\
        ├── service_runner_windows.go      # golang.org/x/sys/windows/svc 服务宿主适配器
        └── tray_windows.go                # 纯 Go Win32 Shell_NotifyIconW 三色托盘、右键菜单、MessageBoxW、Toast、同会话探针
```

---

## Tasks

### Task 1: 环境初始化、配置契约与原子状态持久化 (`internal/config`, `internal/state`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\go.mod`
- Create: `D:\开发\AI工具\antigravity-watchdog\scripts\build.ps1`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\config\config.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\config\config_test.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\state\state.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\state\incident.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\state\state_test.go`

**Interfaces:**
- Consumes: 标准库及 `golang.org/x/sys/windows`（`MoveFileExW`、`FlushFileBuffers`）。
- Produces:
  - `config.Default(userProfile, userSID string) Config`
  - `config.Load(path string) (Config, error)` / `config.SaveAtomic(path string, cfg Config) error`
  - `state.GlobalState`（`"NORMAL" | "DEGRADED" | "TRIPPED"`）
  - `state.State`（含 `SchemaVersion`, `GlobalState`, `WFPGateActive`, `TripID`, `TripCategory`, `TripReason`, `TrippedAt`, `InFlightConversations`, `PausedConversations`, `ConversationOverrides`, `RecentFaults`, `UpdatedAt`）
  - `state.Load(path string) (State, error)` / `state.SaveAtomic(path string, st State) error`
  - `state.WriteIncident(dir string, inc Incident) (string, error)` / `state.MarkIncidentUnlocked(path, actor string, unlockedAt time.Time) error`

- [ ] **Step 1: 安装 Go 1.23+（若未安装）并初始化项目骨架**
  - 检查 `go version`；若未安装，执行 `winget install --id GoLang.Go --exact --accept-source-agreements --accept-package-agreements`，刷新 PATH 后确认 `go version` 输出 `>= go1.23`。
  - 在 `D:\开发\AI工具\antigravity-watchdog` 初始化 Git 仓库与模块：`git init`、`go mod init github.com/murph/antigravity-watchdog`、`go get golang.org/x/sys@latest github.com/Microsoft/go-winio@latest`。
  - 编写 `scripts\build.ps1`（占位先编译所有存在包，`CGO_ENABLED=0 GOARCH=amd64`）。

- [ ] **Step 2: 编写配置与原子状态/事故快照的失败测试 (`config_test.go`, `state_test.go`)**
  - `TestConfigDefaultMatchesSpec`: 断言 `Default` 返回 `short_window_sec=120`、`short_window_max_faults=2`、`consecutive_window_sec=300`、`consecutive_max_faults=3`、`fault_coalesce_sec=10`、`probe_sustained_fail_count=3`、`wfp_escalation_delay_sec=2`、`budget_max_total_tokens=50000000`、`budget_max_uncached_tokens=5000000`、`budget_extend_ratio=0.5`。
  - `TestStateSaveAtomicConcurrentReads`（对应 Review Focus #1）：启动 1 个写 goroutine 连续 200 次调用 `SaveAtomic` 交替写入 `NORMAL`/`TRIPPED` 态，同时 4 个读 goroutine 并发调用 `Load`，断言零 JSON 解析错误、零读取共享冲突错误；另加 `TestStateLoadCorruptReturnsError` 验证损坏 JSON 返回明确 error 而非 panic。
  - `TestWriteAndUnlockIncident`: 验证 `WriteIncident` 生成 `<ts>_<trip_id>.json` 且 `MarkIncidentUnlocked` 原子回填 `unlocked_at` 与 `unlock_actor`。

- [ ] **Step 3: 运行测试确认失败**
  - Run: `cd D:\开发\AI工具\antigravity-watchdog; $env:CGO_ENABLED="0"; go test -v ./internal/config ./internal/state`
  - Expected: FAIL（包/符号未定义）。

- [ ] **Step 4: 实现 `config.go`、`state.go`、`incident.go`**
  - 严格对齐 Spec 8.1 / 8.2 / 8.3 JSON tag（snake_case）。
  - `SaveAtomic` 使用同目录临时文件 + `Sync()` + Windows `MoveFileExW`（`MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH`）；`Load` 使用 `FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE` 打开以防读写竞争。

- [ ] **Step 5: 运行测试确认全部通过并提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/config ./internal/state`
  - Expected: PASS。
  - Commit: `git add go.mod go.sum scripts/build.ps1 internal/config internal/state && git commit -m "feat: add config schema, atomic state persistence, and incident snapshots"`

---

### Task 2: 日志分类器与只读增量 Transcript Tailer (`internal/transcript`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\transcript\classifier.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\transcript\tailer.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\transcript\transcript_test.go`

**Interfaces:**
- Consumes: 标准库、`golang.org/x/sys/windows`（`CreateFileW` 共享标志）。
- Produces:
  - `transcript.EventKind`（`KindIgnoreSelf | KindFatalAuth | KindFatalQuota | KindNetworkFault | KindNonNetworkExcluded | KindSuccessTurn | KindOther`）
  - `transcript.ParsedEvent`（含 `Kind`, `ConversationID`, `StepIndex`, `CreatedAt`, `Model`, `InputTokens`, `OutputTokens`, `CacheReadTokens`, `AttemptNum`, `ErrorText`, `RawType`）
  - `transcript.ClassifyLine(convID string, rawLine []byte) (ParsedEvent, error)`
  - `transcript.Tailer`（`NewTailer(brainRoot string) *Tailer`, `RegisterFile(convID, path string)`, `Poll() ([]ParsedEvent, error)`）

- [ ] **Step 1: 编写分类器与 Tailer 失败测试 (`transcript_test.go`)**
  - `TestClassifyHistoricalSamples`: 构造涵盖 Spec 5.2 全部 6 类样本的测试集（包含实测 503 `attempt 1..6`、`The stream was interrupted...`、`UNAUTHENTICATED/401`、`RESOURCE_EXHAUSTED/429`、`source:"SYSTEM_SDK" error:"[Watchdog ..."`、`source:"MODEL" type:"GENERIC" status:"ERROR" file does not exist`、`Malformed function call`、`PLANNER_RESPONSE` 顶层 `step_index`/`input_tokens`/`output_tokens`/`cache_read_tokens`），断言每条分类、Token 数及 `AttemptNum` 100% 精确。
  - `TestTailerPartialLineAndTruncateReset`（对应 Review Focus #3）：先写入半行无 `\n` 的 JSON，断言 `Poll()` 返回 0 条且不报错；补齐 `\n` 后再次 `Poll()` 返回 1 条完整事件；随后将文件截断重写为更小的新内容，断言偏移重置为 `0` 并正确读出新行；同时测试 `ScanActiveFiles` 仅纳管最近 10 分钟内有更新的 `brain\*\*.system_generated\logs\transcript.jsonl`。

- [ ] **Step 2: 运行测试确认失败**
  - Run: `$env:CGO_ENABLED="0"; go test -v ./internal/transcript`
  - Expected: FAIL。

- [ ] **Step 3: 实现 `classifier.go` 与 `tailer.go`**
  - 严格按 Spec 5.2 排除 `Malformed function call`（先于 `NETWORK_FAULT` 匹配排除）与 `[Watchdog` 自激前缀。
  - `tailer.go` 在 Windows 上使用 `windows.CreateFile`（`GENERIC_READ`, `FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE`, `OPEN_EXISTING`）打开，仅消费完整 `\n` 结尾行。

- [ ] **Step 4: 运行测试确认通过并提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/transcript`
  - Expected: PASS。
  - Commit: `git add internal/transcript && git commit -m "feat: implement transcript classifier and shared-read incremental tailer"`

---

### Task 3: 三域解耦状态机 (`internal/engine/breaker.go`, `internal/engine/behavior.go`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\engine\breaker.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\engine\behavior.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\engine\breaker_test.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\engine\behavior_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/state`。
- Produces:
  - `engine.FaultSignal`（`Source`: `ChannelTranscript | ChannelProbeEdge | ChannelProbeSustained | ChannelProcNet`；`Kind`: `FaultNetwork | FaultFatalAuth | FaultFatalQuota`；`ConvID`; `AttemptNum`; `Message`; `At`）
  - `engine.NetworkBreaker`（`OnFault(sig FaultSignal) BreakerTransition`, `OnSuccessTurn(at time.Time) BreakerTransition`, `Tick(now time.Time) BreakerTransition`, `ForceTrip(category, reason string, at time.Time)`, `Unlock(at time.Time)`, `State() state.GlobalState`）
  - `engine.BehaviorDecision`（`Action`: `BehaviorNone | BehaviorWarn | BehaviorForceAsk | BehaviorPause`；`Reason`；`Metric`）
  - `engine.BehaviorGuard`（`OnInvocationStart(convID string, at time.Time)`, `OnInvocationStop(convID string, at time.Time)`, `OnToolUse(convID, toolName string, args map[string]any, at time.Time) BehaviorDecision`, `OnTokens(convID string, total, uncached int64, at time.Time) BehaviorDecision`, `Tick(now time.Time) map[string]BehaviorDecision`, `ResumeConversation(convID string, grantExtra bool, at time.Time) state.ConversationOverride`）

- [ ] **Step 1: 编写 Domain A/B 与 Domain C 失败测试 (`breaker_test.go`, `behavior_test.go`)**
  - `TestBreakerCoalesceAndAttemptBypass`: 通道 2 与通道 3 在 2 秒内先后上报同一次断网，合并为 1 次故障（保持 `DEGRADED` 不直接跳 `TRIPPED`）；随后在同一会话上于 6 秒后收到 `attempt 2`（`AttemptNum=2`），旁路 10s 合并窗口立刻进入 `TRIPPED`。
  - `TestBreakerSustainedProbeAndRules`: 测试 `120s` 内 2 次独立故障熔断、`300s` 内 3 次连续故障熔断、`PROBE_SUSTAINED_FAIL` 旁路熔断、`DEGRADED` 静默 `120s + SUCCESS_TURN` 自愈、`FATAL_AUTH`/`FATAL_QUOTA` 零容忍秒断、`TRIPPED` 收到多次 `OnSuccessTurn` 绝不自动解锁直到显式 `Unlock`。
  - `TestBehaviorRepeatToolAndActiveClock`: 同一规范化参数（不同 JSON key 顺序产生相同 SHA-256）`60s` 内 3 次返回 `BehaviorWarn`、`120s` 内 5 次返回 `BehaviorForceAsk`；验证 `Stop` 到下次 `PreInvocation` 之间的 60 分钟空闲等待**不计入** `active_turn_duration_sec`（不触发 25m 无进展暂停或 45m 预算暂停），而累计活跃超过阈值时触发 `BehaviorPause`。
  - `TestBehaviorDualTokenBudgetsAndExtend`: 分别验证 `50M total_tokens` 与 `5M uncached_tokens` 80% 预警与 100% 暂停，且调用 `ResumeConversation(..., true)` 按 `+50%` 扩展并重置 `no_progress` 计时。

- [ ] **Step 2: 运行测试确认失败**
  - Run: `$env:CGO_ENABLED="0"; go test -v ./internal/engine`
  - Expected: FAIL。

- [ ] **Step 3: 实现 `breaker.go` 与 `behavior.go`**
  - 规范化 `toolCall.args` 时使用 Go `encoding/json` 对 map key 稳定排序序列化后计算 SHA-256。
  - 实质变更工具判定名单：`write_file`、`edit_file`、`run_command`（不同命令指纹视作新进展；相同失败命令不重置无进展计时）。

- [ ] **Step 4: 运行测试确认通过并提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/engine`
  - Expected: PASS。
  - Commit: `git add internal/engine/breaker.go internal/engine/behavior.go internal/engine/breaker_test.go internal/engine/behavior_test.go && git commit -m "feat: add decoupled network, fatal, and behavior state machines"`

---

### Task 4: 命名管道 IPC 与极速 Hook 客户端 (`internal/ipc`, `internal/hookclient`, `cmd/ag-hook`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\ipc\protocol.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\ipc\pipe_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\ipc\ipc_test.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\hookclient\handler.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\hookclient\handler_test.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\cmd\ag-hook\main.go`

**Interfaces:**
- Consumes: `internal/state`, `github.com/Microsoft/go-winio`。
- Produces:
  - `ipc.PipeName`（`\\.\pipe\AntigravityWatchdog`）
  - `ipc.BuildPipeSDDL(userSID string) string`
  - `ipc.Message` / `ipc.Reply` / `ipc.ProbeReport`（覆盖 `hook_event`, `probe_report`, `status`, `trip`, `unlock`, `resume_conversation`）
  - `ipc.Listen(sddl string, handler HandlerFunc) (net.Listener, error)` / `ipc.Call(pipeName string, msg Message, timeout time.Duration) (Reply, error)`
  - `hookclient.Process(stdin []byte, statePath, pipeName string, timeout time.Duration) []byte`

- [ ] **Step 1: 编写 IPC 与 Hook 客户端失败测试 (`ipc_test.go`, `handler_test.go`)**
  - `TestBuildPipeSDDL`: 断言生成包含 `D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;<user_sid>)` 且 `Listen` 启用 `PIPE_REJECT_REMOTE_CLIENTS`（测试端使用随机测试管道名 `\\.\pipe\ag-watchdog-test-<pid>` 进行本地收发往返测试）。
  - `TestHookClientTrippedOfflineAndOnline`: 当 `state.json` 为 `TRIPPED` 且管道不可达时，`PreInvocation`/`PostInvocation` 仍输出含 `terminationBehavior: "terminate"` 与 `trip_id` 的 JSON，`PreToolUse` 输出 `decision: "deny"`，`SessionStart`/`Stop` 输出 `{}`。
  - `TestHookClientNormalAndPausedAndCorrupt`（对应 Review Focus #1）：`NORMAL` 且管道离线时 fail-open 返回 `{}`；`state.json` JSON 损坏时 fail-open 返回 `{}`；管道正常放行时 `PreToolUse` 永远返回 `{}`（严禁返回 `"allow"`）；管道返回 `force_ask` 时 `PreToolUse` 返回 `decision: "force_ask"`；命中 `paused_conversations` 时 `PreInvocation` 返回 `terminate`。
  - `TestHookClientLatencyBudget`: 基准/计时测试验证离线读取 `state.json` + 输出响应耗时 `<5ms`（整进程冷启动预留 `<30ms`）。

- [ ] **Step 2: 运行测试确认失败**
  - Run: `$env:CGO_ENABLED="0"; go test -v ./internal/ipc ./internal/hookclient`
  - Expected: FAIL。

- [ ] **Step 3: 实现 `protocol.go`, `pipe_windows.go`, `handler.go`, `cmd/ag-hook/main.go`**
  - 严格检查 `cmd/ag-hook` 依赖图：`go list -f '{{.Imports}}' ./cmd/ag-hook` 不得包含 `net/http`、`internal/wfp`、`internal/ui`。

- [ ] **Step 4: 运行测试并编译 `ag-hook.exe` 实测延迟，然后提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/ipc ./internal/hookclient; go build -o bin/ag-hook.exe ./cmd/ag-hook`
  - Expected: PASS，且通过 PowerShell `Measure-Command` 验证管道离线状态下 `ag-hook.exe` 单次冷启动耗时 `<30ms`。
  - Commit: `git add internal/ipc internal/hookclient cmd/ag-hook && git commit -m "feat: implement secure named-pipe IPC and ultra-fast ag-hook binary"`

---

### Task 5: 上游探针与 `language_server.exe` 进程/TCP 遥测 (`internal/probe`, `internal/procnet`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\probe\probe.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\probe\wininet_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\probe\probe_test.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\procnet\proc_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\procnet\tcp_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\procnet\procnet_test.go`

**Interfaces:**
- Consumes: `golang.org/x/sys/windows`、`golang.org/x/sys/windows/registry`。
- Produces:
  - `probe.Outcome`（`Reachable bool`, `TransitionSignal string`: `"" | "PROBE_EDGE_FAIL" | "PROBE_SUSTAINED_FAIL"`, `ConsecutiveFails int`, `LastSuccessAt time.Time`, `ErrorSummary string`）
  - `probe.Tracker`（`NewTracker(sustainedCount int)`, `Record(reachable bool, inFlight bool) Outcome`）
  - `probe.CheckEndpoints(ctx context.Context, endpoints []string, proxyURL *url.URL, timeout time.Duration) (bool, string)`
  - `probe.ReadUserProxyFromHKU(userSID string) (*url.URL, error)`
  - `procnet.ServerProcess`（`PID uint32`, `ExePath string`, `ParentPID uint32`）
  - `procnet.ValidateServerCandidate(exePath, parentName string) bool`
  - `procnet.FindLanguageServer(exeName string) ([]ServerProcess, error)`
  - `procnet.TCPEntry`（`LocalAddr`, `LocalPort`, `RemoteAddr`, `RemotePort`, `State`, `OwningPID`）
  - `procnet.ListNonLoopbackTCP4(pid uint32) ([]TCPEntry, error)`
  - `procnet.DeleteTCPConnection(entry TCPEntry) error`（封装 `iphlpapi.dll` `SetTcpEntry` `MIB_TCP_STATE_DELETE_TCB=12`）
  - `procnet.ChurnTracker`（`Observe(entries []TCPEntry, now time.Time) int`）

- [ ] **Step 1: 编写探针与进程/TCP 遥测失败测试 (`probe_test.go`, `procnet_test.go`)**
  - `TestProbeCheckEndpointsAndTracker`: 用 `httptest.NewTLSServer` 启动两个本地 HTTPS 端点，验证任一返回 HTTP 404/200 即 `Reachable=true`；双端点关闭后，`inFlight=false` 永不发射 `TransitionSignal`；`inFlight=true` 时第 1 次失败发射 `PROBE_EDGE_FAIL`、第 2 次返回 `""`、第 3 次发射 `PROBE_SUSTAINED_FAIL`、恢复后再失败重新发射 `PROBE_EDGE_FAIL`。
  - `TestFindLanguageServerAndChurn`（对应 Review Focus #2）：验证 `ValidateServerCandidate(exePath, parentName)` 拒绝非 Antigravity 路径或非 `Antigravity.exe` 父进程的同名假冒进程；验证 `ChurnTracker` 在 30 秒内新增 4 条不同 `(localPort, remoteIP, 443)` 连接时返回 `4`；验证 `ListNonLoopbackTCP4` 能列出本机真实 TCP 表且过滤掉 `127.0.0.1`。

- [ ] **Step 2: 运行测试确认失败**
  - Run: `$env:CGO_ENABLED="0"; go test -v ./internal/probe ./internal/procnet`
  - Expected: FAIL。

- [ ] **Step 3: 实现 `probe.go`、`wininet_windows.go`、`proc_windows.go`、`tcp_windows.go`**
  - `wininet_windows.go` 读取 `HKU\<userSID>\Software\Microsoft\Windows\CurrentVersion\Internet Settings`（`ProxyEnable == 1` 时解析 `ProxyServer` 支持 `host:port` 与 `https=host:port`）。
  - `proc_windows.go` 使用 `CreateToolhelp32Snapshot` + `QueryFullProcessImageNameW` 获取完整路径与父进程镜像名。

- [ ] **Step 4: 运行测试确认通过并提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/probe ./internal/procnet`
  - Expected: PASS。
  - Commit: `git add internal/probe internal/procnet && git commit -m "feat: add upstream TLS probe with HKU proxy fallback and procnet telemetry"`

---

### Task 6: WFP 动态断网闸门与安全自检器 (`internal/wfp`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\wfp\guids.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\wfp\gate_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\wfp\verify_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\wfp\wfp_test.go`

**Interfaces:**
- Consumes: `internal/procnet`、`golang.org/x/sys/windows`。
- Produces:
  - `wfp.Gate` 接口：`Engage(exePath string, pids []uint32) (killedTCP int, err error)`, `RebindPIDs(exePath string, pids []uint32) (killedTCP int, err error)`, `Disengage() error`, `Active() bool`
  - `wfp.NewDynamicGate() Gate`
  - `wfp.RunVerifySelfTest(exeSelf string) error`（`ag-watchdog verify-wfp` 调用）
  - `wfp.RunProbeTargetMain()`（`ag-watchdog _wfp-probe-target` 内部子进程测试模式）

- [ ] **Step 1: 编写 WFP 结构体布局与控制逻辑失败测试 (`wfp_test.go`)**
  - `TestWFPStructSizesAndAlignments`（amd64 ABI 校验）：在测试中断言 `FWPM_SESSION0`、`FWP_BYTE_BLOB`、`FWP_V4_ADDR_AND_MASK`、`FWP_V6_ADDR_AND_MASK`、`FWP_VALUE0`、`FWPM_FILTER_CONDITION0`、`FWPM_SUBLAYER0`、`FWPM_FILTER0` 的 `unsafe.Sizeof` 与关键字段 `unsafe.Offsetof` 与 Windows 64 位 SDK C ABI 完全一致。
  - `TestDynamicGateMockedRebindAndIdempotent`（对应 Review Focus #2）：验证重复调用 `Engage` 幂等且切换新 `exePath`/新 PID 时调用 `RebindPIDs` 并执行 3 次 `SetTcpEntry` 扫描（`0ms`/`200ms`/`500ms`）；验证 `Disengage()` 释放 `FwpmEngineClose0` 后 `Active() == false`。

- [ ] **Step 2: 运行测试确认失败**
  - Run: `$env:CGO_ENABLED="0"; go test -v ./internal/wfp`
  - Expected: FAIL。

- [ ] **Step 3: 实现 `guids.go`、`gate_windows.go`、`verify_windows.go`**
  - 严格核对 `fwpuclnt.dll` 函数：`FwpmEngineOpen0`、`FwpmEngineClose0`、`FwpmTransactionBegin0`、`FwpmTransactionCommit0`、`FwpmTransactionAbort0`、`FwpmSubLayerAdd0`、`FwpmFilterAdd0`、`FwpmGetAppIdFromFileName0`、`FwpmFreeMemory0`。
  - `Engage` 在单次 WFP 事务内同时向 V4/V6 层写入 Weight `10` Loopback `PERMIT` 与 Weight `5` AppID `BLOCK`（保证 `FWPM_SESSION_FLAG_DYNAMIC` 在会话句柄关闭/崩溃时由内核全自动清理）。
  - `verify_windows.go` 启动自身 `_wfp-probe-target` 子进程，先验证其能连本地环回与外部端点（或本地非环回监听端口/443），再施加动态闸门断言“环回通、外部断、现有连接秒断”，最后关闭闸门断言“1 秒内恢复外部连通”。

- [ ] **Step 4: 运行测试确认通过并提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/wfp`
  - Expected: PASS。
  - Commit: `git add internal/wfp && git commit -m "feat: implement dynamic WFP non-loopback network gate and self-test"`

---

### Task 7: 监控编排协调器 (`internal/engine/coordinator.go`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\engine\coordinator.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\engine\coordinator_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/state`, `internal/transcript`, `internal/ipc`, `internal/probe`, `internal/procnet`, `internal/wfp`, `engine.NetworkBreaker`, `engine.BehaviorGuard`。
- Produces:
  - `engine.Notifier` 接口（`NotifyToast(level, title, body string)`）
  - `engine.Coordinator`（`NewCoordinator(...) *Coordinator`, `HandleHookEvent(msg ipc.Message) ipc.Reply`, `HandleProbeReport(rep ipc.ProbeReport)`, `HandleControl(msg ipc.Message) ipc.Reply`, `Tick(now time.Time)`, `StateSnapshot() state.State`）

- [ ] **Step 1: 编写编排器端到端集成测试（Mock WFP/ProcNet/Notifier） (`coordinator_test.go`)**
  - `TestCoordinatorStage1ThenStage2Escalation`: 模拟会话进入 `IN_FLIGHT` 后出现 2 次网络故障触发 `TRIPPED`，验证 Stage 1 在 `T+0` 原子写 `state.json` 与落盘 `incidents/*.json`；若 2 秒后 `IN_FLIGHT` 仍未清零，自动拉起 Stage 2 `Gate.Engage`。
  - `TestCoordinatorManualEmergencyStopImmediateWFP`: 验证手动 `trip` 指令以 `0s` 延迟立即激活 WFP 闸门并持久化 `MANUAL_EMERGENCY`。
  - `TestCoordinatorBootWhileTrippedNoAutoWFP`: 从 `TRIPPED` 态 `state.json` 重启 `Coordinator`，验证保留 Stage 1 锁存但不自动拉起 WFP；随后收到 `unlock` 才清除状态并允许新任务。
  - `TestCoordinatorProbeFallbackWithoutDoubleCount`（对应 Review Focus #5）：`IN_FLIGHT > 0` 期间由 Tray 上报 1 次失败后 Tray 断线，Coordinator 无缝接管由内部探针继续计数（不因切换重置或重复计为 2 次跳变）。
  - `TestCoordinatorInFlightLeaseTTLAndSilentStall`: 验证孤立 `IN_FLIGHT` 超 `600s` 自动回收；验证 `IN_FLIGHT > 90s` 无 Transcript 更新且伴随探针失败或 `>=4` 次 TCP 抖动时合成发射 `ChannelProcNet` 故障。

- [ ] **Step 2: 运行测试确认失败**
  - Run: `$env:CGO_ENABLED="0"; go test -v ./internal/engine`
  - Expected: FAIL。

- [ ] **Step 3: 实现 `coordinator.go`**
  - 严格分离“服务冷启动读盘（Stage 1 锁存，WFP 默认关闭）”与“运行期触发 `TRIPPED`（0s/2s 升级 WFP）”逻辑；将所有状态变更统一串行化（单 goroutine 事件循环或受锁保护状态），避免数据竞争。

- [ ] **Step 4: 运行测试确认通过并提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/engine`
  - Expected: PASS。
  - Commit: `git add internal/engine/coordinator.go internal/engine/coordinator_test.go && git commit -m "feat: implement multi-channel watchdog coordinator and two-stage escalation"`

---

### Task 8: 安装器、安全 ACL 与 `hooks.json` 合并 (`internal/install`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\install\hooks_json.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\install\acl_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\install\service_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\install\install_test.go`

**Interfaces:**
- Consumes: `internal/config`, `internal/state`, `golang.org/x/sys/windows`, `golang.org/x/sys/windows/svc/mgr`。
- Produces:
  - `install.MergeHooksJSON(existing []byte, hookExePath string) ([]byte, error)`
  - `install.RemoveHooksJSON(existing []byte) ([]byte, error)`
  - `install.ResolveTargetUser(overrideProfile, overrideSID string) (profile, sid string, err error)`
  - `install.EnsureProgramDataACLs(dataDir, userSID string) error`
  - `install.Install(opts InstallOptions) error` / `install.Uninstall(opts InstallOptions) error`

- [ ] **Step 1: 编写安装与 `hooks.json` 合并失败测试 (`install_test.go`)**
  - `TestMergeAndRemoveHooksJSONPreservesExisting`: 构造已有 `"other-plugin"` 配置的 `hooks.json`，断言 `MergeHooksJSON` 生成符合 Spec 5.1 结构的 `"antigravity-watchdog"` 块且完好保留 `"other-plugin"`；再执行 `RemoveHooksJSON` 仅移除 `"antigravity-watchdog"`。
  - `TestResolveTargetUserValidation`（对应 Review Focus #4）：测试存在 `.gemini` 的显式 `--user-profile`/`--user-sid` 成功解析，缺失 `.gemini` 目录时明确拒绝并提示传参，不静默写错目录。

- [ ] **Step 2: 运行测试确认失败**
  - Run: `$env:CGO_ENABLED="0"; go test -v ./internal/install`
  - Expected: FAIL。

- [ ] **Step 3: 实现 `hooks_json.go`、`acl_windows.go`、`service_windows.go`**
  - `acl_windows.go` 使用 `windows.ConvertStringSecurityDescriptorToSecurityDescriptor` + `SetNamedSecurityInfoW`（受保护 DACL `PROTECTED_DACL_SECURITY_INFORMATION`），确保 `C:\ProgramData\AntigravityWatchdog\` 仅 `SY`/`BA` 可写、`userSID` 对 `state.json`/`incidents`/`logs` 只读。
  - `service_windows.go` 注册自启动 Windows Service `AntigravityWatchdog` 与用户登录自启 `Tray` 任务（通过 `schtasks.exe` 或登录自启注册表项面向指定用户创建）。

- [ ] **Step 4: 运行测试确认通过并提交**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./internal/install`
  - Expected: PASS。
  - Commit: `git add internal/install && git commit -m "feat: add safe hooks.json merger, ProgramData ACLs, and Windows service installer"`

---

### Task 9: Windows 服务宿主、纯 Go 系统托盘与多模式 CLI (`internal/ui`, `cmd/ag-watchdog`)

**Files:**
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\ui\service_runner_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\internal\ui\tray_windows.go`
- Create: `D:\开发\AI工具\antigravity-watchdog\cmd\ag-watchdog\main.go`
- Modify: `D:\开发\AI工具\antigravity-watchdog\scripts\build.ps1`

**Interfaces:**
- Consumes: `internal/config`, `internal/state`, `internal/ipc`, `internal/transcript`, `internal/probe`, `internal/procnet`, `internal/wfp`, `internal/engine`, `internal/install`, `golang.org/x/sys/windows/svc`。
- Produces:
  - `ui.RunService(cfg config.Config) error`
  - `ui.RunTray(cfg config.Config) error`
  - `ui.RunStandalone(cfg config.Config) error`
  - 完整 CLI 入口 `ag-watchdog.exe`（支持 `service | tray | run | install | uninstall | status | trip | unlock | verify-wfp | _wfp-probe-target`）

- [ ] **Step 1: 编写 `service_runner_windows.go`、`tray_windows.go` 与 `cmd/ag-watchdog/main.go`**
  - `tray_windows.go` 使用纯 Go Win32 API（`CreateWindowExW` 隐藏消息窗口 + `CreateIconIndirect` 动态绘制绿/黄/红圆点 `HICON` + `Shell_NotifyIconW` 托盘与气泡/Toast 通知 + `CreatePopupMenu`/`TrackPopupMenu` 严格实现 Spec 8.4 菜单结构 + `MessageBoxW(MB_YESNO | MB_ICONWARNING)` 解锁二次确认 + 后台 goroutine 执行同用户会话探针并通过 Named Pipe 上报 Service）。
  - `cmd/ag-watchdog/main.go` 解析所有子命令与标志（`--user-profile`, `--user-sid`, `--reason` 等）。
  - 更新 `scripts/build.ps1` 编译产出 `bin\ag-watchdog.exe` 与 `bin\ag-hook.exe`。

- [ ] **Step 2: 全量编译与单元测试验证**
  - Run: `powershell -ExecutionPolicy Bypass -File .\scripts\build.ps1; $env:CGO_ENABLED="0"; go test -v -count=1 ./...`
  - Expected: 全部单测 PASS，且 `bin\ag-watchdog.exe`、`bin\ag-hook.exe` 均编译成功。

- [ ] **Step 3: 校验 `ag-hook.exe` 依赖隔离**
  - Run: `go list -f '{{join .Deps "\n"}}' ./cmd/ag-hook | Select-String "net/http|wfp|internal/ui|svc"`
  - Expected: 无任何输出（证明极速轻量无重依赖）。

- [ ] **Step 4: 提交**
  - Commit: `git add internal/ui cmd/ag-watchdog scripts/build.ps1 && git commit -m "feat: add Windows service host, pure-Go system tray UI, and CLI entrypoints"`

---

### Task 10: 实机集成验证与安全端到端验收

**Files:**
- Verify only (no product code changes unless fixing a verified bug found during testing).

- [ ] **Step 1: 离线 Hook 性能与契约测试**
  - 实测 `bin\ag-hook.exe` 对 `PreInvocation`、`PreToolUse`、`Stop` 输入在临时 `NORMAL`/`TRIPPED` 样本下的输出和冷启动平均耗时（10 次循环平均 `<30ms`）。

- [ ] **Step 2: 提权实机 WFP 安全自检**
  - 由用户或提权终端执行 `.\bin\ag-watchdog.exe verify-wfp`。
  - Expected: 针对临时测试子进程 `_wfp-probe-target` 验证“回环 127.0.0.1 保持畅通、外部非环回 TCP/443 连接立即被拦且现存连接被切断、关闭 WFP 句柄后 1 秒内恢复连通且零规则残留”，**不触碰正在运行的 `Antigravity.exe` / `language_server.exe`**。

- [ ] **Step 3: 安全端到端安装与受控子 Agent 验收**
  - 执行提权 `install`（或使用隔离测试子目录演练），确认 `C:\ProgramData\AntigravityWatchdog\` ACL、`antigravity-watchdog` 在 `hooks.json` 的安全合并及与用户其他 hook 共存。
  - 通过托盘或 CLI 触发受控软熔断测试，验证新对话/子 Agent 在 `invocationNum: 0` 即被零消耗拦截；模拟网络恢复后验证仍维持 `TRIPPED`；执行 `unlock` 后恢复 `NORMAL` 并验证事故快照 `unlocked_at` 已回填。
  - 测试结束若暂不长期启用，执行 `uninstall` 或确保环境处于用户期待的清晰工作状态（`status` 显示 `NORMAL`）。

- [ ] **Step 4: 最终全量回归与清理**
  - Run: `$env:CGO_ENABLED="0"; go test -v -count=1 ./...`
  - Expected: ALL PASS，无未提交的临时测试产物。
