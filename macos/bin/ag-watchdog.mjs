#!/usr/bin/env node
import fs from 'node:fs';
import { getPaths, loadConfig, saveConfigAtomic } from '../lib/config.mjs';
import { loadState, saveStateAtomic, writeIncidentSnapshot, STATE_NORMAL, STATE_DEGRADED, STATE_TRIPPED } from '../lib/state.mjs';
import { NetworkBreaker, CATEGORY_MANUAL_EMERGENCY } from '../lib/breaker.mjs';
import { BehaviorGuard, BEHAVIOR_FORCE_ASK, BEHAVIOR_PAUSE, BEHAVIOR_WARN } from '../lib/behavior.mjs';
import { KIND_FATAL_AUTH, KIND_FATAL_QUOTA, KIND_NETWORK_FAULT, KIND_SUCCESS_TURN } from '../lib/classifier.mjs';
import { TranscriptTailer } from '../lib/tailer.mjs';
import { runConnectivityProbe } from '../lib/probe.mjs';
import { startIpcServer, callIpc } from '../lib/ipc.mjs';
import { notifyMac } from '../lib/notify.mjs';

export class WatchdogCoordinator {
  constructor(paths, cfg, opts = {}) {
    this.paths = paths;
    this.cfg = cfg;
    this.breaker = new NetworkBreaker(cfg.networkBreaker);
    this.behavior = new BehaviorGuard(cfg.behaviorGuard);
    this.activeConvs = new Set();
    this.consecutiveProbeFails = 0;
    this.lastProbe = null;
    this.probePausedUntilMs = 0;
    this.probeRunner = opts.probeRunner || runConnectivityProbe;

    const initial = loadState(paths.statePath);
    this.breaker.restoreState(initial);
    this.behavior.loadPersisted(initial.pausedConversations, initial.conversationOverrides);

    this.tailer = new TranscriptTailer(cfg.geminiRoot, (ev) => this.handleTranscriptEvent(ev));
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
    if (ev.totalTokens > 0 || ev.uncachedTokens > 0) {
      const dec = this.behavior.onTokens(ev.conversationId, ev.totalTokens, ev.uncachedTokens);
      if (dec.action === BEHAVIOR_PAUSE) {
        this.persistState();
        notifyMac('Antigravity Watchdog 单会话暂停', dec.reason, 'Submarine');
      }
    }

    if (ev.kind === KIND_SUCCESS_TURN) {
      const tr = this.breaker.recordSuccess(ev.conversationId);
      if (tr.changed) {
        this.persistState();
        notifyMac('Antigravity Watchdog 已恢复正常', tr.reason);
      }
      return;
    }

    if (ev.kind === KIND_FATAL_AUTH || ev.kind === KIND_FATAL_QUOTA || ev.kind === KIND_NETWORK_FAULT) {
      const tr = this.breaker.recordFault({
        source: 'transcript',
        kind: ev.kind,
        convId: ev.conversationId,
        attemptNum: ev.attemptNum,
        message: ev.errorText,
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

  handleHookEvent(hook) {
    const eventName = hook?.hookEventName || '';
    const convId = hook?.conversationId || '';

    if (convId && hook?.transcriptPath) {
      this.tailer.registerFile(convId, hook.transcriptPath, true);
    }

    if (this.breaker.state === STATE_TRIPPED) {
      const snap = this.breaker.snapshot();
      return {
        ok: true,
        decision: eventName === 'PreToolUse' ? 'deny' : 'terminate',
        tripId: snap.tripId,
        reason: snap.tripReason,
      };
    }

    if (eventName === 'PreInvocation') {
      if (convId) this.activeConvs.add(convId);
      const dec = this.behavior.onInvocationStart(convId);
      if (dec.action === BEHAVIOR_PAUSE) {
        this.persistState();
        notifyMac('Antigravity Watchdog 单会话暂停', dec.reason, 'Submarine');
        return {
          ok: true,
          decision: 'terminate',
          userMessage: `[Watchdog 单任务保护暂停] 原因：${dec.reason}。请确认后通过顶部菜单栏托盘图标或运行 ag-watchdog.mjs resume --all 解除或追加 +50% 预算。`,
        };
      }
      return { ok: true, decision: 'allow' };
    }

    if (eventName === 'PostInvocation') {
      if (convId) this.activeConvs.delete(convId);
      return { ok: true, decision: 'allow' };
    }

    if (eventName === 'PreToolUse') {
      const toolName = hook?.toolCall?.name || '';
      const toolArgs = hook?.toolCall?.args || {};
      const dec = this.behavior.onToolUse(convId, toolName, toolArgs);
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

    if (eventName === 'Stop') {
      if (convId) {
        this.behavior.onStop(convId);
        if (hook?.fullyIdle !== false) this.activeConvs.delete(convId);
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
        const tr = this.breaker.unlock();
        this.consecutiveProbeFails = 0;
        this.persistState();
        notifyMac('Antigravity Watchdog 已手动解锁', '全局保护已恢复 NORMAL 状态');
        return { ok: true, transition: tr };
      }
      case 'resume_conversation': {
        if (!msg.conversationId) return { ok: false, error: 'missing_conversationId' };
        const ov = this.behavior.resumeConversation(msg.conversationId, msg.grantExtraBudget !== false);
        this.persistState();
        return { ok: true, override: ov };
      }
      default:
        return { ok: false, error: 'unknown_op' };
    }
  }
}

async function runDaemon(paths, cfg) {
  const coord = new WatchdogCoordinator(paths, cfg);
  coord.persistState();
  const server = await startIpcServer(paths.socketPath, (msg) => coord.handleIpc(msg));
  fs.writeFileSync(paths.pidPath, `${process.pid}\n`, { mode: 0o600 });

  const log = (line) => {
    const text = `[${new Date().toISOString()}] ${line}`;
    console.log(text);
    try { fs.appendFileSync(paths.logPath, text + '\n'); } catch { /* ignore */ }
  };

  log(`Antigravity Watchdog (macOS) 已启动 | PID=${process.pid} | 状态=${coord.breaker.state} | Socket=${paths.socketPath}`);

  const tailTimer = setInterval(() => {
    coord.tailer.poll();
    const tr = coord.breaker.tick();
    if (tr.changed) {
      coord.persistState();
      log(`状态迁移: ${tr.from} -> ${tr.to} (${tr.reason})`);
      notifyMac('Antigravity Watchdog 状态恢复', tr.reason);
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
      log(`检测到系统休眠唤醒（时间跳变 ${Math.round((now - lastHeartbeatAt) / 1000)}s），已清零探针计数并暂停主动探针 ${grace.graceSec}s 等待网络/VPN恢复`);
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
    } catch {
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
    } catch {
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
    const st = loadState(paths.statePath);
    const targets = convId === '--all' ? Object.keys(st.pausedConversations || {}) : [convId];
    for (const id of targets) {
      try {
        await callIpc(paths.socketPath, { op: 'resume_conversation', conversationId: id, grantExtraBudget }, 1500);
      } catch {
        const bg = new BehaviorGuard(cfg.behaviorGuard);
        bg.loadPersisted(st.pausedConversations, st.conversationOverrides);
        bg.resumeConversation(id, grantExtraBudget);
        const exp = bg.exportPersisted();
        st.pausedConversations = exp.pausedConversations;
        st.conversationOverrides = exp.conversationOverrides;
        saveStateAtomic(paths.statePath, st);
      }
    }
    console.log(JSON.stringify({ resumed: targets, grantExtraBudget }, null, 2));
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
    } catch {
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

const isMain = import.meta.url === `file://${process.argv[1]}`;
if (isMain) {
  runCli().catch((err) => {
    console.error(err);
    process.exit(1);
  });
}
