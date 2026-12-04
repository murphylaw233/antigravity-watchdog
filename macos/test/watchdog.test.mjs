import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

process.env.WATCHDOG_NO_NOTIFY = '1';

import { defaultConfig, getPaths } from '../lib/config.mjs';
import { saveStateAtomic, loadState, STATE_NORMAL, STATE_DEGRADED, STATE_TRIPPED } from '../lib/state.mjs';
import { classifyLine, KIND_IGNORE_SELF, KIND_FATAL_AUTH, KIND_FATAL_QUOTA, KIND_NETWORK_FAULT, KIND_SERVER_CAPACITY, KIND_NON_NETWORK_EXCLUDED, KIND_SUCCESS_TURN } from '../lib/classifier.mjs';
import { NetworkBreaker } from '../lib/breaker.mjs';
import { BehaviorGuard, canonicalToolHash, BEHAVIOR_NONE, BEHAVIOR_WARN, BEHAVIOR_FORCE_ASK, BEHAVIOR_PAUSE } from '../lib/behavior.mjs';
import { TranscriptTailer } from '../lib/tailer.mjs';
import { parseProxyUrl } from '../lib/probe.mjs';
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

  // Budget pause at 3rd invocation (>= 3)
  assert.equal(bg.onInvocationStart('c2', t0).action, 'NONE');
  assert.equal(bg.onInvocationStart('c2', t0 + 1000).action, 'NONE');
  assert.equal(bg.onInvocationStart('c2', t0 + 2000).action, BEHAVIOR_PAUSE);

  // Resume with +50% additive budget -> maxInvocations becomes 3 + ceil(3 * 0.5) = 5
  const ov = bg.resumeConversation('c2', true, t0 + 4000);
  assert.equal(ov.maxInvocations, 5);
  assert.equal(bg.onInvocationStart('c2', t0 + 5000).action, 'NONE');

  // Steady-state sliding window: 1 call every 30s in 300s window keeps window count=10,
  // yet ONLY calls 10 and 20 fire FORCE_ASK (no spam on 11..19).
  const bgSlide = new BehaviorGuard(cfg);
  for (let i = 1; i <= 25; i += 1) {
    const res = bgSlide.onToolUse('c-slide', 'manage_task', { action: 'list' }, t0 + i * 30_000);
    assert.equal(res.action, (i === 10 || i === 20) ? BEHAVIOR_FORCE_ASK : BEHAVIOR_NONE);
  }

  // Zero-value limits disable checks instead of pausing immediately; ratio=0 adds 0.
  const bgZero = new BehaviorGuard({
    ...defBg,
    enabled: true,
    noProgressPauseMin: 0,
    budgetMaxActiveMin: 0,
    budgetMaxInvocations: 0,
    budgetMaxTotalTokens: 0,
    budgetMaxUncachedTokens: 0,
    budgetExtendRatio: 0,
  });
  for (let i = 0; i < 5; i += 1) {
    assert.equal(bgZero.onInvocationStart('c-zero', t0 + i * 1000).action, BEHAVIOR_NONE);
    assert.equal(bgZero.onTokens('c-zero', 100_000_000, 10_000_000, t0 + i * 1000).action, BEHAVIOR_NONE);
  }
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

    // 3. PostInvocation stays active between steps; Stop returns to idle and skips probe
    coord.handleHookEvent({ hookEventName: 'PostInvocation', conversationId: 'c1' });
    const midRes = await coord.runProbeTick(t0 + 130_000);
    assert.equal(midRes.reachable, false);
    assert.equal(probeCalls, 3);
    assert.equal(coord.breaker.state, STATE_DEGRADED);

    coord.handleHookEvent({ hookEventName: 'Stop', conversationId: 'c1' });
    const stopRes = await coord.runProbeTick(t0 + 140_000);
    assert.equal(stopRes.skipped, 'idle');
    assert.equal(probeCalls, 3);

    // 4. Genuine sustained outage after grace & window expiry while active still trips at 3rd fail
    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c2' });
    await coord.runProbeTick(t0 + 450_000);
    await coord.runProbeTick(t0 + 465_000);
    assert.equal(coord.breaker.state, STATE_DEGRADED);
    await coord.runProbeTick(t0 + 480_000);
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
    cfg.behaviorGuard.budgetMaxInvocations = 2;
    const coord = new WatchdogCoordinator(paths, cfg);

    // Trigger a pause on c1
    assert.equal(coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c1' }).decision, 'allow');
    const p1 = coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c1' });
    assert.equal(p1.decision, 'terminate');
    assert.equal(p1.suppressInject, false);
    const p2 = coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'c1' });
    assert.equal(p2.decision, 'terminate');
    assert.equal(p2.suppressInject, true);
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

test('classifier edge cases: EOF case sensitivity, null JSON, BOM, PLANNER_RESPONSE priority', () => {
  assert.equal(classifyLine('c1', 'null'), null);
  assert.equal(classifyLine('c1', '[1,2,3]'), null);
  assert.equal(
    classifyLine('c1', '\uFEFF' + JSON.stringify({ source: 'SYSTEM', type: 'ERROR_MESSAGE', error: 'typeof value failed; whereof unknown' })).kind,
    'OTHER'
  );
  assert.equal(
    classifyLine('c1', JSON.stringify({ source: 'SYSTEM', type: 'ERROR_MESSAGE', error: 'unexpected EOF reading response' })).kind,
    KIND_NETWORK_FAULT
  );
  assert.equal(
    classifyLine('c1', JSON.stringify({
      source: 'MODEL',
      type: 'PLANNER_RESPONSE',
      status: 'DONE',
      content: 'Malformed function call fixed',
      created_at: 'not-a-date',
    })).kind,
    KIND_SUCCESS_TURN
  );
});

test('breaker restoreState DEGRADED heals and convMaxAttempt resets on fresh attempt 1', () => {
  const cfg = defaultConfig().networkBreaker;
  const b = new NetworkBreaker(cfg);
  const t0 = 1_700_000_000_000;

  b.restoreState({
    version: 1,
    globalState: STATE_DEGRADED,
    degradedSince: new Date(t0).toISOString(),
    recentFaults: [],
  });
  b.recordSuccess('c1', t0 + 10_000);
  const heal = b.tick(t0 + 130_000);
  assert.equal(heal.to, STATE_NORMAL);

  // Attempt 1 -> Attempt 2 should escalate even after an older attempt 3 on same conv outside coalesce
  const b2 = new NetworkBreaker(cfg);
  b2.recordFault({ source: 'transcript', kind: 'NETWORK_FAULT', convId: 'c1', attemptNum: 3, message: 'err3', atMs: t0 });
  b2.recordFault({ source: 'transcript', kind: 'NETWORK_FAULT', convId: 'c1', attemptNum: 1, message: 'err1', atMs: t0 + 30_000 });
  const trip = b2.recordFault({ source: 'transcript', kind: 'NETWORK_FAULT', convId: 'c1', attemptNum: 2, message: 'err2', atMs: t0 + 32_000 });
  assert.equal(trip.to, STATE_TRIPPED);
});

test('tailer handles multi-byte UTF-8 incomplete lines cleanly until newline completes', () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ag-wd-tail-'));
  try {
    const tPath = path.join(dir, 'transcript.jsonl');
    const lineObj = { source: 'MODEL', type: 'PLANNER_RESPONSE', status: 'DONE', content: '中文测试边界完整' };
    const fullBuf = Buffer.from(JSON.stringify(lineObj) + '\n', 'utf8');
    // Split right inside a 3-byte Chinese UTF-8 character
    const splitAt = fullBuf.indexOf(0xe4) + 1;
    fs.writeFileSync(tPath, fullBuf.subarray(0, splitAt));

    const events = [];
    const tailer = new TranscriptTailer(dir, (ev) => events.push(ev));
    tailer.registerFile('conv-utf8', tPath, false);
    tailer.poll();
    assert.equal(events.length, 0);

    fs.appendFileSync(tPath, fullBuf.subarray(splitAt));
    tailer.poll();
    assert.equal(events.length, 1);
    assert.equal(events[0].kind, KIND_SUCCESS_TURN);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('ag-hook suppresses repeated chat injections via live daemon while keeping offline fail-closed latch', async () => {
  const { dir, paths } = makeTmpEnv();
  try {
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    const coord = new WatchdogCoordinator(paths, cfg);
    const server = await startIpcServer(paths.socketPath, (msg) => coord.handleIpc(msg));
    try {
      await callIpc(paths.socketPath, { op: 'trip', reason: '防刷屏测试' });
      const first = JSON.parse(await processHookStdin(
        JSON.stringify({ hookEventName: 'PreInvocation', conversationId: 'conv-spam' }),
        { statePath: paths.statePath, socketPath: paths.socketPath, timeoutMs: 500 }
      ));
      assert.equal(first.terminationBehavior, 'terminate');
      assert.ok(Array.isArray(first.injectSteps) && first.injectSteps.length === 1);

      const second = JSON.parse(await processHookStdin(
        JSON.stringify({ hookEventName: 'PreInvocation', conversationId: 'conv-spam' }),
        { statePath: paths.statePath, socketPath: paths.socketPath, timeoutMs: 500 }
      ));
      assert.deepEqual(second, { terminationBehavior: 'terminate' });
    } finally {
      server.close();
    }
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('parseProxyUrl supports scheme-less, basic auth, and socks5 URLs safely', () => {
  assert.deepEqual(parseProxyUrl('127.0.0.1:7890'), {
    host: '127.0.0.1', port: 7890, type: 'http', username: '', password: '',
  });
  assert.deepEqual(parseProxyUrl('socks5h://alice:s3cr3t@127.0.0.1:1080'), {
    host: '127.0.0.1', port: 1080, type: 'socks5', username: 'alice', password: 's3cr3t',
  });
  assert.equal(parseProxyUrl(''), null);
});

test('server model capacity 503 is classified as SERVER_CAPACITY and never trips global breaker', () => {
  const { dir, paths } = makeTmpEnv();
  try {
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    const coord = new WatchdogCoordinator(paths, cfg);
    for (let attempt = 1; attempt <= 4; attempt += 1) {
      const line = JSON.stringify({
        source: 'SYSTEM',
        type: 'ERROR_MESSAGE',
        error: `API error (attempt ${attempt}): transport error (Unavailable, HTTP 503): No capacity available for model gemini-4-neon-high on the server`,
      });
      const ev = classifyLine('conv-cap', line);
      assert.equal(ev.kind, KIND_SERVER_CAPACITY);
      assert.equal(ev.attemptNum, attempt);
      coord.handleTranscriptEvent(ev);
    }
    assert.equal(coord.breaker.state, STATE_NORMAL);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('Stop with fullyIdle=false clears activeConvs, and lease TTL reclaims orphaned active sessions', async () => {
  const { dir, paths } = makeTmpEnv();
  try {
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    let probeCalls = 0;
    const coord = new WatchdogCoordinator(paths, cfg, {
      probeRunner: async () => {
        probeCalls += 1;
        return { reachable: false, checkedAt: new Date().toISOString(), errorSummary: 'timeout' };
      },
    });
    const t0 = 1_750_000_000_000;

    // Stop with fullyIdle: false (e.g. background daemon/subagent) must still clear active state
    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'conv-bg' }, t0);
    assert.equal(coord.activeConvs.has('conv-bg'), true);
    coord.handleHookEvent({ hookEventName: 'Stop', conversationId: 'conv-bg', fullyIdle: false }, t0 + 5000);
    assert.equal(coord.activeConvs.size, 0);
    assert.equal((await coord.runProbeTick(t0 + 6000)).skipped, 'idle');
    assert.equal(probeCalls, 0);

    // Orphaned session (missed Stop) is reclaimed after 10m lease TTL
    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'conv-orphan' }, t0 + 10_000);
    assert.equal(coord.activeConvs.has('conv-orphan'), true);
    const expiredRes = await coord.runProbeTick(t0 + 10_000 + 601_000);
    assert.equal(expiredRes.skipped, 'idle');
    assert.equal(coord.activeConvs.size, 0);
    assert.equal(probeCalls, 0);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('unlock ignores trailing attempt>=2 faults from pre-unlock invocation while tripping on fresh invocation', () => {
  const { dir, paths } = makeTmpEnv();
  try {
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    const coord = new WatchdogCoordinator(paths, cfg);
    const t0 = 1_750_000_000_000;

    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'conv-retry' }, t0);
    coord.handleTranscriptEvent({
      kind: KIND_NETWORK_FAULT, conversationId: 'conv-retry', attemptNum: 1, errorText: 'API error (attempt 1): i/o timeout', createdAt: new Date(t0 + 1000),
    });
    coord.handleTranscriptEvent({
      kind: KIND_NETWORK_FAULT, conversationId: 'conv-retry', attemptNum: 2, errorText: 'API error (attempt 2): i/o timeout', createdAt: new Date(t0 + 5000),
    });
    assert.equal(coord.breaker.state, STATE_TRIPPED);

    // User unlocks while language_server's same pre-unlock request emits trailing attempt 3 and 4
    coord.handleIpc({ op: 'unlock' });
    assert.equal(coord.breaker.state, STATE_NORMAL);

    coord.handleTranscriptEvent({
      kind: KIND_NETWORK_FAULT, conversationId: 'conv-retry', attemptNum: 3, errorText: 'API error (attempt 3): i/o timeout', createdAt: new Date(t0 + 15_000),
    });
    coord.handleTranscriptEvent({
      kind: KIND_NETWORK_FAULT, conversationId: 'conv-retry', attemptNum: 4, errorText: 'API error (attempt 4): i/o timeout', createdAt: new Date(t0 + 35_000),
    });
    assert.equal(coord.breaker.state, STATE_NORMAL);

    // A brand-new invocation after unlock still trips normally on real network faults
    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'conv-retry' }, t0 + 60_000);
    coord.handleTranscriptEvent({
      kind: KIND_NETWORK_FAULT, conversationId: 'conv-retry', attemptNum: 1, errorText: 'API error (attempt 1): i/o timeout', createdAt: new Date(t0 + 61_000),
    });
    coord.handleTranscriptEvent({
      kind: KIND_NETWORK_FAULT, conversationId: 'conv-retry', attemptNum: 2, errorText: 'API error (attempt 2): i/o timeout', createdAt: new Date(t0 + 65_000),
    });
    assert.equal(coord.breaker.state, STATE_TRIPPED);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test('Domain C periodic tickBehavior pauses conversation when active duration budget expires mid-turn', () => {
  const { dir, paths } = makeTmpEnv();
  try {
    const cfg = defaultConfig();
    cfg.geminiRoot = dir;
    cfg.behaviorGuard.enabled = true;
    cfg.behaviorGuard.budgetMaxActiveMin = 2;
    const coord = new WatchdogCoordinator(paths, cfg);
    const t0 = 1_750_000_000_000;

    coord.handleHookEvent({ hookEventName: 'PreInvocation', conversationId: 'conv-long' }, t0);
    assert.equal(coord.tickBehavior(t0 + 60_000).length, 0);
    const paused = coord.tickBehavior(t0 + 125_000);
    assert.equal(paused.length, 1);
    assert.equal(paused[0].convId, 'conv-long');
    assert.equal(coord.activeConvs.has('conv-long'), false);
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});
