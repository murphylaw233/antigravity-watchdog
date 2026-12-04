#!/usr/bin/env node
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { getPaths, loadConfig, saveConfigAtomic } from '../lib/config.mjs';
import { loadState, saveStateAtomic, writeIncidentSnapshot, STATE_NORMAL, STATE_DEGRADED, STATE_TRIPPED } from '../lib/state.mjs';
import { NetworkBreaker, CATEGORY_MANUAL_EMERGENCY } from '../lib/breaker.mjs';
import { BehaviorGuard, BEHAVIOR_FORCE_ASK, BEHAVIOR_PAUSE, BEHAVIOR_WARN } from '../lib/behavior.mjs';
import { KIND_FATAL_AUTH, KIND_FATAL_QUOTA, KIND_NETWORK_FAULT, KIND_SERVER_CAPACITY, KIND_SUCCESS_TURN } from '../lib/classifier.mjs';
import { TranscriptTailer } from '../lib/tailer.mjs';
import { runConnectivityProbe } from '../lib/probe.mjs';
import { startIpcServer, callIpc } from '../lib/ipc.mjs';
import { notifyMac } from '../lib/notify.mjs';

const DEFAULT_ACTIVE_LEASE_TTL_MS = 10 * 60 * 1000;
const MAX_LOG_FILE_BYTES = 1024 * 1024;

export class WatchdogCoordinator {
  constructor(paths, cfg, opts = {}) {
    this.paths = paths;
    this.cfg = cfg;
    this.breaker = new NetworkBreaker(cfg.networkBreaker);
    this.behavior = new BehaviorGuard(cfg.behaviorGuard);
    this.activeConvs = new Set();
    this.activeConvLeases = new Map();
    this.preUnlockConvs = new Set();
    this.notifiedTrip = new Map();
    this.notifiedPause = new Map();
    this.consecutiveProbeFails = 0;
    this.lastProbe = null;
    this.probePausedUntilMs = 0;
    this.probeRunner = opts.probeRunner || runConnectivityProbe;

    const initial = loadState(paths.statePath);
    this.breaker.restoreState(initial);
    this.behavior.loadPersisted(initial.pausedConversations, initial.conversationOverrides);

    this.tailer = new TranscriptTailer(cfg.geminiRoot, (ev) => this.handleTranscriptEvent(ev));
    this.tailer.discoverActiveFiles(true);

    if (!this.cfg.behaviorGuard.enabled && Object.keys(initial.pausedConversations || {}).length > 0) {
      this.behavior.setEnabled(false);
      this.persistState();
    }
  }

  activeLeaseTtlMs() {
    const sec = Number(this.cfg.probe?.activeLeaseTtlSec ?? 600);
    return Math.max(30, Number.isFinite(sec) ? sec : 600) * 1000;
  }

  markActive(convId, nowMs = Date.now()) {
    if (!convId) return;
    this.activeConvs.add(convId);
    this.activeConvLeases.set(convId, nowMs);
    this.preUnlockConvs.delete(convId);
  }

  touchActive(convId, nowMs = Date.now()) {
    if (!convId || !this.activeConvs.has(convId)) return;
    this.activeConvLeases.set(convId, nowMs);
  }

  clearActive(convId) {
    if (!convId) return;
    this.activeConvs.delete(convId);
    this.activeConvLeases.delete(convId);
    this.preUnlockConvs.delete(convId);
  }

  reclaimExpiredActive(nowMs = Date.now()) {
    if (this.activeConvs.size === 0) return [];
    const ttlMs = this.activeLeaseTtlMs();
    const reclaimed = [];
    for (const convId of Array.from(this.activeConvs)) {
      const lastAt = this.activeConvLeases.get(convId) || 0;
      if (lastAt <= 0 || nowMs - lastAt >= ttlMs) {
        this.activeConvs.delete(convId);
        this.activeConvLeases.delete(convId);
        this.behavior.onStop(convId, nowMs);
        reclaimed.push(convId);
      }
    }
    return reclaimed;
  }

  tickBehavior(nowMs = Date.now()) {
    const pausedList = this.behavior.tick(nowMs);
    if (pausedList.length === 0) return pausedList;
    for (const { convId, decision } of pausedList) {
      this.clearActive(convId);
      notifyMac('Antigravity Watchdog 单会话暂停', decision.reason, 'Submarine');
    }
    this.persistState();
    return pausedList;
  }

  shouldSuppressTripInject(convId, tripId) {
    if (!convId) return false;
    const key = tripId || 'tripped';
    if (this.notifiedTrip.get(convId) === key) return true;
    this.notifiedTrip.set(convId, key);
    return false;
  }

  shouldSuppressPauseInject(convId, pausedAt) {
    if (!convId) return false;
    const key = pausedAt || 'paused';
    if (this.notifiedPause.get(convId) === key) return true;
    this.notifiedPause.set(convId, key);
    return false;
  }

  persistState() {
    const snap = this.breaker.snapshot();
    const beh = this.behavior.exportPersisted();
    const st = {
      version: 1,
      ...snap,
      pausedConversations: beh.pausedConversations,
      conversationOverrides: beh.conversationOverrides,
    };
    saveStateAtomic(this.paths.statePath, st);
    return st;
  }

  recordIncident(transition) {
    if (!transition || transition.to !== STATE_TRIPPED || !transition.changed) return null;
    const incident = {
      tripId: transition.tripId,
      category: transition.category,
      reason: transition.reason,
      trippedAt: transition.trippedAt,
      activeConversations: Array.from(this.activeConvs),
      recentFaults: transition.faults || [],
      lastProbe: this.lastProbe,
    };
    const file = writeIncidentSnapshot(this.paths.incidentsDir, incident);
    notifyMac('Antigravity Watchdog 已熔断', `${transition.reason}（需手动解锁）`, 'Basso');
    return file;
  }

  handleTranscriptEvent(ev) {
    if (!ev) return;
    const atMs = ev.createdAt instanceof Date && Number.isFinite(ev.createdAt.getTime())
      ? ev.createdAt.getTime()
      : Date.now();
    if (ev.conversationId) {
      this.touchActive(ev.conversationId, Date.now());
    }

    if (ev.totalTokens > 0 || ev.uncachedTokens > 0) {
      const dec = this.behavior.onTokens(ev.conversationId, ev.totalTokens, ev.uncachedTokens, atMs);
      if (dec.action === BEHAVIOR_PAUSE) {
        this.clearActive(ev.conversationId);
        this.persistState();
        notifyMac('Antigravity Watchdog 单会话暂停', dec.reason, 'Submarine');
      }
    }

    if (ev.kind === KIND_SERVER_CAPACITY) {
      return;
    }

    if (ev.kind === KIND_SUCCESS_TURN) {
      if (ev.conversationId) this.preUnlockConvs.delete(ev.conversationId);
      const tr = this.breaker.recordSuccess(ev.conversationId, atMs);
      if (tr.changed) {
        this.persistState();
        notifyMac('Antigravity Watchdog 已恢复正常', tr.reason);
      }
      return;
    }

    if (ev.kind === KIND_FATAL_AUTH || ev.kind === KIND_FATAL_QUOTA || ev.kind === KIND_NETWORK_FAULT) {
      if (ev.kind === KIND_NETWORK_FAULT && ev.conversationId && this.preUnlockConvs.has(ev.conversationId)) {
        if (ev.attemptNum >= 2) {
          return;
        }
        this.preUnlockConvs.delete(ev.conversationId);
      }
      const tr = this.breaker.recordFault({
        source: 'transcript',
        kind: ev.kind,
        convId: ev.conversationId,
        attemptNum: ev.attemptNum,
        message: ev.errorText,
        atMs,
      });
      if (tr.changed) {
        this.persistState();
        if (tr.to === STATE_TRIPPED) {
          this.recordIncident(tr);
        } else if (tr.to === STATE_DEGRADED) {
          notifyMac('Antigravity Watchdog 观察预警', tr.reason);
        }
      }
    }
  }

  handleHookEvent(hook, nowMs = Date.now()) {
    const eventName = hook?.hookEventName || '';
    const convId = hook?.conversationId || '';

    if (convId && hook?.transcriptPath) {
      this.tailer.registerFile(convId, hook.transcriptPath, true);
    }

    if (eventName === 'Stop') {
      if (convId) {
        this.behavior.onStop(convId, nowMs);
        this.clearActive(convId);
      }
      return { ok: true, decision: 'allow' };
    }

    if (this.breaker.state === STATE_TRIPPED) {
      const snap = this.breaker.snapshot();
      const suppressInject = (eventName === 'PreInvocation' || eventName === 'PostInvocation')
        ? this.shouldSuppressTripInject(convId, snap.tripId)
        : false;
      return {
        ok: true,
        decision: eventName === 'PreToolUse' ? 'deny' : 'terminate',
        suppressInject,
        tripId: snap.tripId,
        reason: snap.tripReason,
      };
    }

    if (eventName === 'PreInvocation') {
      const dec = this.behavior.onInvocationStart(convId, nowMs);
      if (dec.action === BEHAVIOR_PAUSE) {
        this.clearActive(convId);
        this.persistState();
        const suppressInject = this.shouldSuppressPauseInject(convId, dec.pausedAt);
        if (!suppressInject) {
          notifyMac('Antigravity Watchdog 单会话暂停', dec.reason, 'Submarine');
        }
        return {
          ok: true,
          decision: 'terminate',
          suppressInject,
          userMessage: `[Watchdog 单任务保护暂停] 原因：${dec.reason}。请确认后通过顶部菜单栏托盘图标或运行 ag-watchdog.mjs resume --all 解除或追加 +50% 预算。`,
        };
      }
      if (convId) this.markActive(convId, nowMs);
      return { ok: true, decision: 'allow' };
    }

    if (eventName === 'PostInvocation') {
      if (convId) this.touchActive(convId, nowMs);
      if (convId && this.cfg.behaviorGuard.enabled) {
        const c = this.behavior.convs.get(convId);
        if (c && c.paused) {
          const suppressInject = this.shouldSuppressPauseInject(convId, c.pausedAt);
          return {
            ok: true,
            decision: 'terminate',
            suppressInject,
            userMessage: `[Watchdog 单任务保护暂停] 原因：${c.pauseReason}。请确认后通过顶部菜单栏托盘图标或运行 ag-watchdog.mjs resume --all 解除或追加 +50% 预算。`,
          };
        }
      }
      return { ok: true, decision: 'allow' };
    }

    if (eventName === 'PreToolUse') {
      if (convId) this.touchActive(convId, nowMs);
      const toolName = hook?.toolCall?.name || '';
      const toolArgs = hook?.toolCall?.args || {};
      const dec = this.behavior.onToolUse(convId, toolName, toolArgs, nowMs);
      if (dec.action === BEHAVIOR_PAUSE) {
        this.persistState();
        return { ok: true, decision: 'deny', reason: dec.reason };
      }
      if (dec.action === BEHAVIOR_FORCE_ASK) {
        notifyMac('Antigravity Watchdog 重复调用确认', dec.reason);
        return { ok: true, decision: 'force_ask', reason: dec.reason };
      }
      if (dec.action === BEHAVIOR_WARN) {
        notifyMac('Antigravity Watchdog 重复调用预警', dec.reason);
      }
      return { ok: true, decision: 'allow' };
    }

    return { ok: true, decision: 'allow' };
  }

  notifySystemWake(nowMs = Date.now()) {
    const graceSec = Math.max(0, Number(this.cfg.probe.wakeGraceSec ?? 45));
    this.consecutiveProbeFails = 0;
    this.probePausedUntilMs = Math.max(this.probePausedUntilMs, nowMs + graceSec * 1000);
    return { pausedUntilMs: this.probePausedUntilMs, graceSec };
  }

  async runProbeTick(nowMs = Date.now()) {
    this.reclaimExpiredActive(nowMs);
    if (!this.cfg.probe.enabled || this.breaker.state === STATE_TRIPPED) return { skipped: 'disabled_or_tripped' };
    if (this.cfg.probe.onlyWhenActive && this.activeConvs.size === 0) {
      this.consecutiveProbeFails = 0;
      return { skipped: 'idle' };
    }
    if (nowMs < this.probePausedUntilMs) {
      this.consecutiveProbeFails = 0;
      return { skipped: 'wake_grace', remainingMs: this.probePausedUntilMs - nowMs };
    }
    const res = await this.probeRunner(this.cfg.probe.endpoints, this.cfg.probe.timeoutSec);
    if (this.breaker.state === STATE_TRIPPED) {
      return { skipped: 'disabled_or_tripped' };
    }
    if (Date.now() < this.probePausedUntilMs) {
      this.consecutiveProbeFails = 0;
      return { skipped: 'wake_grace', remainingMs: Math.max(0, this.probePausedUntilMs - Date.now()) };
    }
    this.lastProbe = res;
    if (res.reachable) {
      this.consecutiveProbeFails = 0;
      return { reachable: true };
    }
    this.consecutiveProbeFails += 1;
    const isSustained = this.consecutiveProbeFails >= this.cfg.networkBreaker.probeSustainedFailCount;
    if (this.consecutiveProbeFails === 1 || isSustained) {
      const tr = this.breaker.recordFault({
        source: isSustained ? 'probe_sustained' : 'probe_edge',
        kind: 'NETWORK_FAULT',
        message: res.errorSummary || 'HTTPS 探针不可达',
        atMs: nowMs,
      });
      if (tr.changed) {
        this.persistState();
        if (tr.to === STATE_TRIPPED) this.recordIncident(tr);
        else if (tr.to === STATE_DEGRADED) notifyMac('Antigravity Watchdog 网络波动', tr.reason);
      }
    }
    return { reachable: false, consecutiveProbeFails: this.consecutiveProbeFails };
  }

  handleIpc(msg) {
    switch (msg?.op) {
      case 'hook_event':
        return this.handleHookEvent(msg.hook);
      case 'status': {
        const behSummary = this.behavior.summary();
        const pausedCount = Object.values(behSummary).filter((v) => v.paused).length;
        return {
          ok: true,
          status: {
            pid: process.pid,
            ...this.breaker.snapshot(),
            activeConversations: Array.from(this.activeConvs),
            behaviorEnabled: Boolean(this.cfg.behaviorGuard.enabled),
            pausedCount,
            behavior: behSummary,
            lastProbe: this.lastProbe,
          },
        };
      }
      case 'set_behavior': {
        const enabled = Boolean(msg.enabled);
        const res = this.behavior.setEnabled(enabled);
        if (!res.enabled) {
          this.notifiedPause.clear();
        }
        this.cfg.behaviorGuard.enabled = res.enabled;
        saveConfigAtomic(this.paths.configPath, this.cfg);
        this.persistState();
        const extra = res.releasedConversations.length > 0
          ? `，已自动放行 ${res.releasedConversations.length} 个暂停会话`
          : '';
        notifyMac(
          `Antigravity Watchdog Domain C ${res.enabled ? '已开启' : '已关闭'}`,
          res.enabled ? '单任务行为护栏已启用' : `单任务行为护栏已关闭${extra}`
        );
        return { ok: true, ...res };
      }
      case 'resume_all_conversations': {
        const grantExtraBudget = msg.grantExtraBudget !== false;
        const resumed = [];
        for (const [convId, info] of Object.entries(this.behavior.summary())) {
          if (info.paused) {
            this.behavior.resumeConversation(convId, grantExtraBudget);
            this.notifiedPause.delete(convId);
            resumed.push(convId);
          }
        }
        this.persistState();
        return { ok: true, resumed, grantExtraBudget };
      }
      case 'trip': {
        const tr = this.breaker.manualTrip(msg.reason || '用户手动触发紧急熔断');
        this.persistState();
        const incidentFile = this.recordIncident(tr);
        return { ok: true, transition: tr, incidentFile };
      }
      case 'unlock': {
        for (const convId of this.activeConvs) this.preUnlockConvs.add(convId);
        for (const f of this.breaker.recentFaults || []) {
          if (f.convId) this.preUnlockConvs.add(f.convId);
        }
        const tr = this.breaker.unlock();
        this.consecutiveProbeFails = 0;
        this.activeConvs.clear();
        this.activeConvLeases.clear();
        this.notifiedTrip.clear();
        this.notifiedPause.clear();
        this.persistState();
        notifyMac('Antigravity Watchdog 已手动解锁', '全局保护已恢复 NORMAL 状态');
        return { ok: true, transition: tr };
      }
      case 'resume_conversation': {
        if (!msg.conversationId) return { ok: false, error: 'missing_conversationId' };
        const ov = this.behavior.resumeConversation(msg.conversationId, msg.grantExtraBudget !== false);
        this.notifiedPause.delete(msg.conversationId);
        this.persistState();
        return { ok: true, override: ov };
      }
      default:
        return { ok: false, error: 'unknown_op' };
    }
  }
}

async function runDaemon(paths, cfg) {
  try {
    const existing = await callIpc(paths.socketPath, { op: 'status' }, 300);
    if (existing?.ok) {
      console.log(`Antigravity Watchdog 守护进程已在运行 (PID=${existing.status?.pid || 'unknown'})。`);
      return;
    }
  } catch { /* no active daemon on socket */ }

  const coord = new WatchdogCoordinator(paths, cfg);
  coord.persistState();
  const server = await startIpcServer(paths.socketPath, (msg) => coord.handleIpc(msg));
  fs.writeFileSync(paths.pidPath, `${process.pid}\n`, { mode: 0o600 });

  const log = (line) => {
    const text = `[${new Date().toISOString()}] ${line}`;
    if (process.stdout.isTTY) console.log(text);
    try {
      if (fs.existsSync(paths.logPath) && fs.statSync(paths.logPath).size >= MAX_LOG_FILE_BYTES) {
        fs.renameSync(paths.logPath, `${paths.logPath}.1`);
      }
      fs.appendFileSync(paths.logPath, text + '\n', { mode: 0o600 });
    } catch { /* ignore */ }
  };

  log(`Antigravity Watchdog (macOS) 已启动 | PID=${process.pid} | 状态=${coord.breaker.state} | Socket=${paths.socketPath}`);

  const tailTimer = setInterval(() => {
    try {
      const now = Date.now();
      coord.tailer.poll();
      const reclaimed = coord.reclaimExpiredActive(now);
      for (const convId of reclaimed) {
        log(`已自动回收超时未结束的活跃会话租约: ${convId}`);
      }
      coord.tickBehavior(now);
      const tr = coord.breaker.tick(now);
      if (tr.changed) {
        coord.persistState();
        log(`状态迁移: ${tr.from} -> ${tr.to} (${tr.reason})`);
        notifyMac('Antigravity Watchdog 状态恢复', tr.reason);
      }
    } catch (err) {
      log(`tailTimer 异常: ${err?.message || err}`);
    }
  }, 1500);

  let probeRunning = false;
  let lastProbeAt = 0;
  let lastHeartbeatAt = Date.now();
  const probeTimer = setInterval(async () => {
    const now = Date.now();
    const jumpThresholdMs = Math.max(5, Number(cfg.probe.wakeJumpThresholdSec ?? 15)) * 1000;
    if (now - lastHeartbeatAt > jumpThresholdMs) {
      const grace = coord.notifySystemWake(now);
      lastProbeAt = now;
      if (coord.activeConvs.size > 0 || coord.breaker.state !== STATE_NORMAL) {
        log(`检测到系统休眠唤醒（时间跳变 ${Math.round((now - lastHeartbeatAt) / 1000)}s），已清零探针计数并暂停主动探针 ${grace.graceSec}s 等待网络/VPN恢复`);
      }
    }
    lastHeartbeatAt = now;

    if (probeRunning) return;
    if (cfg.probe.onlyWhenActive && coord.activeConvs.size === 0) {
      coord.consecutiveProbeFails = 0;
      return;
    }
    const intervalSec = coord.activeConvs.size > 0 ? cfg.probe.activeIntervalSec : cfg.probe.idleIntervalSec;
    if (now - lastProbeAt < intervalSec * 1000) return;
    probeRunning = true;
    lastProbeAt = now;
    try {
      await coord.runProbeTick(now);
    } finally {
      probeRunning = false;
    }
  }, 2000);

  const shutdown = () => {
    clearInterval(tailTimer);
    clearInterval(probeTimer);
    server.close();
    try { fs.unlinkSync(paths.socketPath); } catch { /* ignore */ }
    try { fs.unlinkSync(paths.pidPath); } catch { /* ignore */ }
    log('Watchdog 守护进程已停止。');
    process.exit(0);
  };
  process.on('SIGINT', shutdown);
  process.on('SIGTERM', shutdown);
}

function isDaemonOfflineErr(err) {
  const code = err?.code || '';
  return code === 'ENOENT' || code === 'ECONNREFUSED' || code === 'ENOTSOCK';
}

async function runCli() {
  const cmd = process.argv[2] || 'status';
  const paths = getPaths();
  const cfg = loadConfig(paths.configPath);

  if (cmd === 'daemon') {
    await runDaemon(paths, cfg);
    return;
  }

  if (cmd === 'test-probe') {
    const res = await runConnectivityProbe(cfg.probe.endpoints, cfg.probe.timeoutSec);
    console.log(JSON.stringify(res, null, 2));
    return;
  }

  if (cmd === 'status') {
    try {
      const reply = await callIpc(paths.socketPath, { op: 'status' }, 1500);
      console.log(JSON.stringify({ daemonRunning: true, ...reply.status }, null, 2));
    } catch {
      const st = loadState(paths.statePath);
      console.log(JSON.stringify({ daemonRunning: false, ...st }, null, 2));
    }
    return;
  }

  if (cmd === 'trip') {
    const reason = process.argv.slice(3).join(' ').trim() || '用户手动触发紧急熔断';
    try {
      const reply = await callIpc(paths.socketPath, { op: 'trip', reason }, 1500);
      console.log(JSON.stringify({ via: 'ipc', ...reply }, null, 2));
    } catch (err) {
      if (!isDaemonOfflineErr(err)) throw err;
      // Offline direct latch: works even if daemon is not running!
      const st = loadState(paths.statePath);
      const b = new NetworkBreaker(cfg.networkBreaker);
      b.restoreState(st);
      const tr = b.manualTrip(reason);
      const next = { ...st, ...b.snapshot() };
      saveStateAtomic(paths.statePath, next);
      const file = tr.changed ? writeIncidentSnapshot(paths.incidentsDir, {
        tripId: tr.tripId, category: CATEGORY_MANUAL_EMERGENCY, reason, trippedAt: tr.trippedAt, offline: true,
      }) : null;
      notifyMac('Antigravity Watchdog 已离线熔断', `${reason}（需手动解锁）`, 'Basso');
      console.log(JSON.stringify({ via: 'offline_state_file', transition: tr, incidentFile: file }, null, 2));
    }
    return;
  }

  if (cmd === 'unlock') {
    try {
      const reply = await callIpc(paths.socketPath, { op: 'unlock' }, 1500);
      console.log(JSON.stringify({ via: 'ipc', ...reply }, null, 2));
    } catch (err) {
      if (!isDaemonOfflineErr(err)) throw err;
      const st = loadState(paths.statePath);
      const next = {
        ...st,
        globalState: STATE_NORMAL,
        tripId: '',
        tripCategory: '',
        tripReason: '',
        trippedAt: '',
        degradedSince: '',
        recentFaults: [],
      };
      saveStateAtomic(paths.statePath, next);
      notifyMac('Antigravity Watchdog 已手动解锁', '全局保护已恢复 NORMAL 状态');
      console.log(JSON.stringify({ via: 'offline_state_file', globalState: STATE_NORMAL }, null, 2));
    }
    return;
  }

  if (cmd === 'resume') {
    const convId = process.argv[3];
    if (!convId) {
      console.error('用法: ag-watchdog.mjs resume <conversationId|--all> [--no-extra]');
      process.exit(1);
    }
    const grantExtraBudget = !process.argv.includes('--no-extra');
    if (convId === '--all') {
      try {
        const reply = await callIpc(paths.socketPath, { op: 'resume_all_conversations', grantExtraBudget }, 1500);
        console.log(JSON.stringify({ via: 'ipc', ...reply }, null, 2));
      } catch (err) {
        if (!isDaemonOfflineErr(err)) throw err;
        const st = loadState(paths.statePath);
        const targets = Object.keys(st.pausedConversations || {});
        const bg = new BehaviorGuard(cfg.behaviorGuard);
        bg.loadPersisted(st.pausedConversations, st.conversationOverrides);
        for (const id of targets) bg.resumeConversation(id, grantExtraBudget);
        const exp = bg.exportPersisted();
        st.pausedConversations = exp.pausedConversations;
        st.conversationOverrides = exp.conversationOverrides;
        saveStateAtomic(paths.statePath, st);
        console.log(JSON.stringify({ via: 'offline_state_file', resumed: targets, grantExtraBudget }, null, 2));
      }
      return;
    }

    try {
      const reply = await callIpc(paths.socketPath, { op: 'resume_conversation', conversationId: convId, grantExtraBudget }, 1500);
      console.log(JSON.stringify({ via: 'ipc', resumed: [convId], grantExtraBudget, ...reply }, null, 2));
    } catch (err) {
      if (!isDaemonOfflineErr(err)) throw err;
      const st = loadState(paths.statePath);
      const bg = new BehaviorGuard(cfg.behaviorGuard);
      bg.loadPersisted(st.pausedConversations, st.conversationOverrides);
      bg.resumeConversation(convId, grantExtraBudget);
      const exp = bg.exportPersisted();
      st.pausedConversations = exp.pausedConversations;
      st.conversationOverrides = exp.conversationOverrides;
      saveStateAtomic(paths.statePath, st);
      console.log(JSON.stringify({ via: 'offline_state_file', resumed: [convId], grantExtraBudget }, null, 2));
    }
    return;
  }

  if (cmd === 'behavior') {
    const action = (process.argv[3] || 'status').toLowerCase();
    if (action === 'status') {
      try {
        const reply = await callIpc(paths.socketPath, { op: 'status' }, 1500);
        console.log(JSON.stringify({ daemonRunning: true, enabled: reply.status.behaviorEnabled, pausedCount: reply.status.pausedCount }, null, 2));
      } catch {
        const st = loadState(paths.statePath);
        console.log(JSON.stringify({ daemonRunning: false, enabled: Boolean(cfg.behaviorGuard.enabled), pausedCount: Object.keys(st.pausedConversations || {}).length }, null, 2));
      }
      return;
    }
    if (action !== 'on' && action !== 'off') {
      console.error('用法: ag-watchdog.mjs behavior <on|off|status>');
      process.exit(1);
    }
    const enabled = action === 'on';
    try {
      const reply = await callIpc(paths.socketPath, { op: 'set_behavior', enabled }, 1500);
      console.log(JSON.stringify({ via: 'ipc', ...reply }, null, 2));
    } catch (err) {
      if (!isDaemonOfflineErr(err)) throw err;
      cfg.behaviorGuard.enabled = enabled;
      saveConfigAtomic(paths.configPath, cfg);
      const released = [];
      if (!enabled) {
        const st = loadState(paths.statePath);
        released.push(...Object.keys(st.pausedConversations || {}));
        st.pausedConversations = {};
        saveStateAtomic(paths.statePath, st);
      }
      console.log(JSON.stringify({ via: 'offline_config', enabled, releasedConversations: released }, null, 2));
    }
    return;
  }

  console.error(`未知命令: ${cmd} (支持: daemon | status | trip | unlock | resume | behavior | test-probe)`);
  process.exit(1);
}

function isExecutedDirectly() {
  if (!process.argv[1]) return false;
  try {
    return import.meta.url === pathToFileURL(fs.realpathSync(process.argv[1])).href;
  } catch {
    return import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;
  }
}

if (isExecutedDirectly()) {
  runCli().catch((err) => {
    console.error(err);
    process.exit(1);
  });
}
