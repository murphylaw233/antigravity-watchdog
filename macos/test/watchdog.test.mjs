import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

process.env.WATCHDOG_NO_NOTIFY = '1';

import { defaultConfig, getPaths } from '../lib/config.mjs';
import { saveStateAtomic, loadState, STATE_NORMAL, STATE_DEGRADED, STATE_TRIPPED } from '../lib/state.mjs';
import { classifyLine, KIND_IGNORE_SELF, KIND_FATAL_AUTH, KIND_FATAL_QUOTA, KIND_NETWORK_FAULT, KIND_NON_NETWORK_EXCLUDED, KIND_SUCCESS_TURN } from '../lib/classifier.mjs';
import { NetworkBreaker } from '../lib/breaker.mjs';
import { BehaviorGuard, canonicalToolHash, BEHAVIOR_WARN, BEHAVIOR_FORCE_ASK, BEHAVIOR_PAUSE } from '../lib/behavior.mjs';
import { processHookStdin } from '../bin/ag-hook.mjs';
import { WatchdogCoordinator } from '../bin/ag-watchdog.mjs';
import { startIpcServer, callIpc } from '../lib/ipc.mjs';

function makeTmpEnv() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ag-wd-test-'));
  return { dir, paths: getPaths(dir) };
}

test('transcript classifier distinguishes self, malformed, auth, quota, network, success', () => {
  assert.equal(classifyLine('c1', JSON.stringify({ source: 'SYSTEM_SDK', error: '[Watchdog 已熔断] test' })).kind, KIND_IGNORE_SELF);
  assert.equal(classifyLine('c1', JSON.stringify({ source: 'MODEL', type: 'PLANNER_RESPONSE', status: 'DONE', input_tokens: 100, output_tokens: 50, cache_read_tokens: 200 })).kind, KIND_SUCCESS_TURN);
  assert.equal(classifyLine('c1', JSON.stringify({ source: 'MODEL', type: 'GENERIC', status: 'ERROR', content: 'Malformed function call' })).kind, KIND_NON_NETWORK_EXCLUDED);
  assert.equal(classifyLine('c1', JSON.stringify({ source: 'SYSTEM', type: 'ERROR_MESSAGE', error: 'code 401 UNAUTHENTICATED' })).kind, KIND_FATAL_AUTH);
  assert.equal(classifyLine('c1', JSON.stringify({ source: 'SYSTEM', type: 'ERROR_MESSAGE', error: 'code 429 RESOURCE_EXHAUSTED quota' })).kind, KIND_FATAL_QUOTA);
  const netEv = classifyLine('c1', JSON.stringify({ source: 'SYSTEM', type: 'ERROR_MESSAGE', error: 'API error (attempt 3): TLS handshake timeout' }));
  assert.equal(netEv.kind, KIND_NETWORK_FAULT);
  assert.equal(netEv.attemptNum, 3);
});

test('Domain A & B NetworkBreaker: coalescing, escalation, auto-heal from DEGRADED, strict latch on TRIPPED', () => {
  const cfg = defaultConfig().networkBreaker;
  const b = new NetworkBreaker(cfg);
  const t0 = 1_700_000_000_000;

  // First fault -> DEGRADED
  const r1 = b.recordFault({ source: 'transcript', kind: 'NETWORK_FAULT', convId: 'c1', attemptNum: 1, message: 'timeout', atMs: t0 });
  assert.equal(r1.to, STATE_DEGRADED);
  assert.equal(r1.changed, true);

  // Coalesced fault within 10s with same attempt -> ignored
  const r2 = b.recordFault({ source: 'probe_edge', kind: 'NETWORK_FAULT', message: 'timeout', atMs: t0 + 3000 });
  assert.equal(r2.coalesced, true);
  assert.equal(b.state, STATE_DEGRADED);

  // Success + quiet window -> heals back to NORMAL
  b.recordSuccess('c1', t0 + 10_000);
  const heal = b.tick(t0 + 130_000);
  assert.equal(heal.to, STATE_NORMAL);
  assert.equal(heal.changed, true);

  // Attempt escalation within short window -> TRIPPED
  b.recordFault({ source: 'transcript', kind: 'NETWORK_FAULT', convId: 'c2', attemptNum: 1, message: 'API error (attempt 1)', atMs: t0 + 200_000 });
  const trip = b.recordFault({ source: 'transcript', kind: 'NETWORK_FAULT', convId: 'c2', attemptNum: 2, message: 'API error (attempt 2)', atMs: t0 + 205_000 });
  assert.equal(trip.to, STATE_TRIPPED);
  assert.ok(trip.tripId.startsWith('WD-'));

  // Once TRIPPED, success + tick NEVER auto-unlocks
  b.recordSuccess('c2', t0 + 500_000);
  b.tick(t0 + 999_999);
  assert.equal(b.state, STATE_TRIPPED);

  // Explicit unlock resets to NORMAL
  b.unlock();
  assert.equal(b.state, STATE_NORMAL);

  // Domain B: 429 fatal quota trips immediately from NORMAL
  const quotaTrip = b.recordFault({ source: 'transcript', kind: 'FATAL_QUOTA', convId: 'c3', message: 'code 429', atMs: t0 + 1_000_000 });
  assert.equal(quotaTrip.to, STATE_TRIPPED);
});

test('Domain C BehaviorGuard: off by default, 300s/10x multiples force_ask, invocation budget pause, +50% resume', () => {
  const defBg = defaultConfig().behaviorGuard;
  assert.equal(defBg.enabled, false);
  assert.equal(defBg.repeatToolWarnCount, 0);
  assert.equal(defBg.repeatToolAskCount, 10);
  assert.equal(defBg.repeatToolAskWindowSec, 300);

  const cfg = { ...defBg, enabled: true, budgetMaxInvocations: 3 };
  const bg = new BehaviorGuard(cfg);
  const t0 = 1_700_000_000_000;

  assert.equal(canonicalToolHash('read_file', { b: 2, a: 1 }), canonicalToolHash('read_file', { a: 1, b: 2 }));

  // Repeated identical tool calls: 1..9 -> NONE, 10 -> FORCE_ASK, 11..19 -> NONE, 20 -> FORCE_ASK
  for (let i = 1; i <= 20; i += 1) {
    const res = bg.onToolUse('c1', 'run_command', { cmd: 'ls' }, t0 + i * 1000);
    assert.equal(res.action, i % 10 === 0 ? BEHAVIOR_FORCE_ASK : 'NONE');
  }

  // Optional warn threshold still works when explicitly configured > 0
  const bgWarn = new BehaviorGuard({ ...cfg, repeatToolWarnCount: 3 });
  assert.equal(bgWarn.onToolUse('c-warn', 'run_command', { cmd: 'ls' }, t0 + 1000).action, 'NONE');
  assert.equal(bgWarn.onToolUse('c-warn', 'run_command', { cmd: 'ls' }, t0 + 2000).action, 'NONE');
  assert.equal(bgWarn.onToolUse('c-warn', 'run_command', { cmd: 'ls' }, t0 + 3000).action, BEHAVIOR_WARN);

  // Budget pause at 4th invocation (> 3)
  assert.equal(bg.onInvocationStart('c2', t0).action, 'NONE');
  assert.equal(bg.onInvocationStart('c2', t0 + 1000).action, 'NONE');
  assert.equal(bg.onInvocationStart('c2', t0 + 2000).action, 'NONE');
  assert.equal(bg.onInvocationStart('c2', t0 + 3000).action, BEHAVIOR_PAUSE);

  // Resume with +50% budget -> maxInvocations becomes ceil(3 * 1.5) = 5
  const ov = bg.resumeConversation('c2', true, t0 + 4000);
  assert.equal(ov.maxInvocations, 5);
  assert.equal(bg.onInvocationStart('c2', t0 + 5000).action, 'NONE');
});

test('ag-hook fails open when daemon offline, enforces offline TRIPPED latch, and honors live IPC force_ask', async () => {
  const { dir, paths } = makeTmpEnv();
  try {
    // 1. Daemon offline & NORMAL -> fail-open
    const out1 = await processHookStdin(JSON.stringify({ hookEventName: 'PreToolUse', conversationId: 'c1', toolCall: { name: 'read_file', args: {} } }), { statePath: paths.statePath, socketPath: paths.socketPath, timeoutMs: 200 });
    assert.deepEqual(JSON.parse(out1), { decision: 'allow' });

    const out2 = await processHookStdin(JSON.stringify({ hookEventName: 'PreInvocation', conversationId: 'c1' }), { statePath: paths.statePath, socketPath: paths.socketPath, timeoutMs: 200 });
    assert.deepEqual(JSON.parse(out2), {});

    // 2. Offline TRIPPED latch -> blocks PreInvocation & PreToolUse with zero daemon running
    saveStateAtomic(paths.statePath, {
      ...loadState(paths.statePath),
      globalState: STATE_TRIPPED,
      tripId: 'WD-TEST-001',
      tripReason: '手动急停测试',
    });

    const out3 = JSON.parse(await processHookStdin(JSON.stringify({ hookEventName: 'PreInvocation', conversationId: 'c1' }), { statePath: paths.statePath, socketPath: '' }));
    assert.equal(out3.terminationBehavior, 'terminate');
    assert.ok(out3.injectSteps[0].errorMessage.userMessage.includes('WD-TEST-001'));

    const out4 = JSON.parse(await processHookStdin(JSON.stringify({ hookEventName: 'PreToolUse', conversationId: 'c1', toolCall: { name: 'run_command', args: {} } }), { statePath: paths.statePath, socketPath: '' }));
    assert.equal(out4.decision, 'deny');

    // 3. Live coordinator IPC: unlock, enable Domain C, trigger 10 identical tool calls -> force_ask, then manual trip -> incident file
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    cfg.behaviorGuard.enabled = true;
    const coord = new WatchdogCoordinator(paths, cfg);
    const server = await startIpcServer(paths.socketPath, (msg) => coord.handleIpc(msg));
    try {
      const unlockRes = await callIpc(paths.socketPath, { op: 'unlock' });
      assert.equal(unlockRes.ok, true);
      assert.equal(loadState(paths.statePath).globalState, STATE_NORMAL);

      let lastDecision;
      for (let i = 0; i < 10; i += 1) {
        const resp = await processHookStdin(
          JSON.stringify({ hookEventName: 'PreToolUse', conversationId: 'conv-loop', toolCall: { name: 'run_command', args: { cmd: 'echo hi' } } }),
          { statePath: paths.statePath, socketPath: paths.socketPath, timeoutMs: 1000 }
        );
        lastDecision = JSON.parse(resp);
      }
      assert.equal(lastDecision.decision, 'force_ask');

      const tripRes = await callIpc(paths.socketPath, { op: 'trip', reason: '演练急停' });
      assert.equal(tripRes.ok, true);
      assert.ok(fs.existsSync(tripRes.incidentFile));
    } finally {
      server.close();
    }
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('active-only probe & sleep/wake grace period prevent lid-close VPN false trips', async () => {
  const { dir, paths } = makeTmpEnv();
  try {
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    let probeCalls = 0;
    const failingProbe = async () => {
      probeCalls += 1;
      return { reachable: false, checkedAt: new Date().toISOString(), errorSummary: 'ENOTFOUND' };
    };
    const coord = new WatchdogCoordinator(paths, cfg, { probeRunner: failingProbe });
    const t0 = 1_700_000_000_000;

    // 1. Idle (including SessionStart without PreInvocation) -> skips probe
    coord.handleHookEvent({ hookEventName: 'SessionStart', conversationId: 'c1' });
    const idleRes = await coord.runProbeTick(t0);
    assert.equal(idleRes.skipped, 'idle');
    assert.equal(probeCalls, 0);
    assert.equal(coord.breaker.state, STATE_NORMAL);

    // 2. PreInvocation activates probe; 2 fails then wake grace resets count and pauses probing
    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c1' });
    await coord.runProbeTick(t0 + 1000);
    await coord.runProbeTick(t0 + 15_000);
    assert.equal(probeCalls, 2);
    assert.equal(coord.consecutiveProbeFails, 2);

    coord.notifySystemWake(t0 + 20_000);
    assert.equal(coord.consecutiveProbeFails, 0);
    const graceRes = await coord.runProbeTick(t0 + 40_000);
    assert.equal(graceRes.skipped, 'wake_grace');
    assert.equal(probeCalls, 2);

    // 3. PostInvocation returns to idle -> skips probe again
    coord.handleHookEvent({ hookEventName: 'PostInvocation', conversationId: 'c1' });
    const postRes = await coord.runProbeTick(t0 + 100_000);
    assert.equal(postRes.skipped, 'idle');
    assert.equal(probeCalls, 2);

    // 4. Genuine sustained outage after grace while active still trips at 3rd fail
    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c2' });
    await coord.runProbeTick(t0 + 200_000);
    await coord.runProbeTick(t0 + 215_000);
    assert.equal(coord.breaker.state, STATE_DEGRADED);
    await coord.runProbeTick(t0 + 230_000);
    assert.equal(coord.breaker.state, STATE_TRIPPED);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('Domain C runtime toggle persists config and auto-releases paused conversations when disabled', async () => {
  const { dir, paths } = makeTmpEnv();
  try {
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    cfg.behaviorGuard.enabled = true;
    cfg.behaviorGuard.budgetMaxInvocations = 1;
    const coord = new WatchdogCoordinator(paths, cfg);

    // Trigger a pause on c1
    assert.equal(coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c1' }).decision, 'allow');
    assert.equal(coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c1' }).decision, 'terminate');
    assert.equal(coord.handleIpc({ op: 'status' }).status.pausedCount, 1);

    // Turn Domain C off via IPC -> releases c1 and persists config
    const offRes = coord.handleIpc({ op: 'set_behavior', enabled: false });
    assert.equal(offRes.ok, true);
    assert.equal(offRes.enabled, false);
    assert.deepEqual(offRes.releasedConversations, ['c1']);
    assert.equal(coord.handleIpc({ op: 'status' }).status.behaviorEnabled, false);
    assert.equal(coord.handleIpc({ op: 'status' }).status.pausedCount, 0);
    assert.equal(JSON.parse(fs.readFileSync(paths.configPath, 'utf8')).behaviorGuard.enabled, false);

    // Subsequent invocations are allowed while Domain C is off
    assert.equal(coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c1' }).decision, 'allow');

    // Turn Domain C back on
    const onRes = coord.handleIpc({ op: 'set_behavior', enabled: true });
    assert.equal(onRes.ok, true);
    assert.equal(onRes.enabled, true);
    assert.equal(JSON.parse(fs.readFileSync(paths.configPath, 'utf8')).behaviorGuard.enabled, true);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
