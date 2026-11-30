#!/usr/bin/env node
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { getPaths } from '../lib/config.mjs';
import { callIpc } from '../lib/ipc.mjs';
import { loadState, STATE_TRIPPED } from '../lib/state.mjs';

const ALLOW_TOOL = JSON.stringify({ decision: 'allow' });
const EMPTY_JSON = '{}';
const TERMINATE_SILENT = JSON.stringify({ terminationBehavior: 'terminate' });

function failOpen(eventName) {
  return eventName === 'PreToolUse' ? ALLOW_TOOL : EMPTY_JSON;
}

function makeTerminate(userMessage) {
  return JSON.stringify({
    injectSteps: [{ errorMessage: { userMessage } }],
    terminationBehavior: 'terminate',
  });
}

function makeToolDecision(decision, reason) {
  return JSON.stringify({ decision, reason });
}

async function queryDaemonShort(sockPath, payload, timeoutMs) {
  if (!sockPath) return null;
  const shortMs = Math.min(Math.max(50, timeoutMs || 150), 150);
  try {
    const reply = await callIpc(sockPath, { op: 'hook_event', hook: payload }, shortMs);
    return reply && reply.ok ? reply : null;
  } catch {
    return null;
  }
}

export async function processHookStdin(rawStdin, { statePath, socketPath, timeoutMs = 1500 } = {}) {
  const paths = getPaths();
  const stPath = statePath || paths.statePath;
  const sockPath = socketPath !== undefined ? socketPath : paths.socketPath;

  const trimmed = String(rawStdin || '').replace(/^\uFEFF/, '').trim();
  if (!trimmed) return EMPTY_JSON;

  let payload;
  try {
    payload = JSON.parse(trimmed);
  } catch {
    return trimmed.includes('"PreToolUse"') ? ALLOW_TOOL : EMPTY_JSON;
  }

  const eventName = payload.hookEventName || '';
  const convId = payload.conversationId || '';
  const st = loadState(stPath);

  // 1. Highest priority: offline global TRIPPED latch (works even if daemon stopped)
  if (st.globalState === STATE_TRIPPED) {
    if (eventName === 'PreInvocation' || eventName === 'PostInvocation') {
      if (sockPath && convId) {
        const reply = await queryDaemonShort(sockPath, payload, timeoutMs);
        if (reply?.suppressInject) return TERMINATE_SILENT;
      }
      const msg = `[Watchdog 已熔断 | ID:${st.tripId}] 原因：${st.tripReason}。为避免额度损失已中止所有任务；确认恢复正常后请通过顶部菜单栏托盘图标或运行 ag-watchdog.mjs unlock 手动解锁。`;
      return makeTerminate(msg);
    }
    if (eventName === 'PreToolUse') {
      return makeToolDecision('deny', '[Watchdog 已熔断] 任务已锁定，请手动解锁后再继续。');
    }
    if (eventName === 'Stop' && sockPath) {
      try { await callIpc(sockPath, { op: 'hook_event', hook: payload }, timeoutMs); } catch { /* ignore */ }
    }
    return EMPTY_JSON;
  }

  // 2. Second priority: per-conversation soft pause in state.json
  if (convId && st.pausedConversations && st.pausedConversations[convId]) {
    const paused = st.pausedConversations[convId];
    if (eventName === 'PreInvocation' || eventName === 'PostInvocation') {
      if (sockPath) {
        const reply = await queryDaemonShort(sockPath, payload, timeoutMs);
        if (reply) {
          if (reply.decision === 'allow') return EMPTY_JSON;
          if (reply.suppressInject) return TERMINATE_SILENT;
        }
      }
      const msg = `[Watchdog 单任务保护暂停] 原因：${paused.reason}。该会话已暂停，请通过顶部菜单栏托盘图标或运行 ag-watchdog.mjs resume --all 解除暂停并追加 +50% 预算。`;
      return makeTerminate(msg);
    }
    if (eventName === 'PreToolUse') {
      return makeToolDecision('deny', '该任务已触发单任务保护暂停，请确认后解除。');
    }
    if (eventName === 'Stop' && sockPath) {
      try { await callIpc(sockPath, { op: 'hook_event', hook: payload }, timeoutMs); } catch { /* ignore */ }
    }
    return EMPTY_JSON;
  }

  // 3. Forward live event to daemon via Unix socket (fail-open if daemon isn't running)
  if (!sockPath) return failOpen(eventName);

  let reply;
  try {
    reply = await callIpc(sockPath, { op: 'hook_event', hook: payload }, timeoutMs);
  } catch {
    return failOpen(eventName);
  }

  if (!reply || !reply.ok) return failOpen(eventName);

  if (eventName === 'PreInvocation' || eventName === 'PostInvocation') {
    if (reply.decision === 'terminate') {
      if (reply.suppressInject) return TERMINATE_SILENT;
      const msg = reply.userMessage ||
        (reply.tripId
          ? `[Watchdog 已熔断 | ID:${reply.tripId}] 原因：${reply.reason}。为避免额度损失已中止所有任务；确认恢复正常后请手动解锁。`
          : `[Watchdog 已拦截] 原因：${reply.reason || '任务已中止'}。`);
      return makeTerminate(msg);
    }
    return EMPTY_JSON;
  }

  if (eventName === 'PreToolUse') {
    if (reply.decision === 'deny') {
      return makeToolDecision('deny', reply.reason || '[Watchdog] 工具调用已被拒绝。');
    }
    if (reply.decision === 'force_ask') {
      return makeToolDecision('force_ask', reply.reason || '[Watchdog] 检测到短时间内多次重复相同工具调用，请确认是否继续。');
    }
    return ALLOW_TOOL;
  }

  return EMPTY_JSON;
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
  let stdin = '';
  process.stdin.setEncoding('utf8');
  process.stdin.on('data', (chunk) => { stdin += chunk; });
  process.stdin.on('end', async () => {
    try {
      const out = await processHookStdin(stdin);
      process.stdout.write(out);
    } catch {
      process.stdout.write(stdin.includes('"PreToolUse"') ? ALLOW_TOOL : EMPTY_JSON);
    }
  });
}
