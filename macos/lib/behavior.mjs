import crypto from 'node:crypto';

export const BEHAVIOR_NONE = 'NONE';
export const BEHAVIOR_WARN = 'WARN';
export const BEHAVIOR_FORCE_ASK = 'FORCE_ASK';
export const BEHAVIOR_PAUSE = 'PAUSE';

const DEFAULT_LEASE_TTL_MS = 600 * 1000;
const PROGRESS_TOOLS = new Set([
  'write_file', 'edit_file', 'write_to_file', 'replace_file_content',
  'multi_replace_file_content', 'create_file', 'apply_edits', 'mcp_agy-fast_fast_apply_edits',
]);

function canonicalize(value) {
  if (value === null || typeof value !== 'object') return value;
  if (Array.isArray(value)) return value.map(canonicalize);
  const out = {};
  for (const key of Object.keys(value).sort()) {
    out[key] = canonicalize(value[key]);
  }
  return out;
}

export function canonicalToolHash(toolName, args) {
  const normalized = canonicalize(args && typeof args === 'object' ? args : {});
  const payload = `${toolName}\0${JSON.stringify(normalized)}`;
  return crypto.createHash('sha256').update(payload).digest('hex');
}

export class BehaviorGuard {
  constructor(cfg) {
    this.cfg = cfg;
    this.convs = new Map();
  }

  setEnabled(enabled) {
    this.cfg.enabled = Boolean(enabled);
    const releasedConversations = [];
    if (!this.cfg.enabled) {
      for (const [convId, c] of this.convs.entries()) {
        if (c.paused) {
          c.paused = false;
          c.pauseReason = '';
          c.pauseMetric = '';
          c.pausedAt = '';
          c.toolCalls.clear();
          c.toolStreaks.clear();
          c.toolLastAskStreak.clear();
          c.toolLastWarnStreak.clear();
          releasedConversations.push(convId);
        }
      }
    }
    return { enabled: this.cfg.enabled, releasedConversations };
  }

  getOrCreate(convId) {
    let c = this.convs.get(convId);
    if (!c) {
      c = {
        inFlight: false,
        inFlightSince: 0,
        accumulatedActiveMs: 0,
        progressAnchorMs: 0,
        invocations: 0,
        invocationsSinceProgress: 0,
        totalTokens: 0,
        uncachedTokens: 0,
        paused: false,
        pauseReason: '',
        pauseMetric: '',
        pausedAt: '',
        toolCalls: new Map(),
        toolStreaks: new Map(),
        toolLastAskStreak: new Map(),
        toolLastWarnStreak: new Map(),
        seenCmds: new Set(),
        override: {},
      };
      this.convs.set(convId, c);
    }
    return c;
  }

  loadPersisted(pausedMap = {}, overridesMap = {}) {
    for (const [convId, ov] of Object.entries(overridesMap || {})) {
      const c = this.getOrCreate(convId);
      c.override = { ...ov };
    }
    for (const [convId, p] of Object.entries(pausedMap || {})) {
      const c = this.getOrCreate(convId);
      c.paused = true;
      c.pauseReason = p.reason || '已软暂停';
      c.pauseMetric = p.metric || 'persisted';
      c.pausedAt = p.pausedAt || '';
    }
  }

  exportPersisted() {
    const pausedConversations = {};
    const conversationOverrides = {};
    for (const [convId, c] of this.convs.entries()) {
      if (c.paused) {
        pausedConversations[convId] = {
          reason: c.pauseReason,
          metric: c.pauseMetric,
          pausedAt: c.pausedAt || new Date().toISOString(),
        };
      }
      if (c.override && Object.keys(c.override).length > 0) {
        conversationOverrides[convId] = { ...c.override };
      }
    }
    return { pausedConversations, conversationOverrides };
  }

  liveActiveMs(c, nowMs) {
    if (!c.inFlight || !c.inFlightSince) return c.accumulatedActiveMs;
    const delta = Math.max(0, Math.min(nowMs - c.inFlightSince, DEFAULT_LEASE_TTL_MS));
    return c.accumulatedActiveMs + delta;
  }

  closeTurn(c, nowMs) {
    if (c.inFlight && c.inFlightSince) {
      const delta = Math.max(0, Math.min(nowMs - c.inFlightSince, DEFAULT_LEASE_TTL_MS));
      c.accumulatedActiveMs += delta;
    }
    c.inFlight = false;
    c.inFlightSince = 0;
  }

  effectiveLimits(c) {
    const ov = c.override || {};
    return {
      maxActiveMin: ov.maxActiveMin ?? this.cfg.budgetMaxActiveMin,
      maxInvocations: ov.maxInvocations ?? this.cfg.budgetMaxInvocations,
      maxTotalTokens: ov.maxTotalTokens ?? this.cfg.budgetMaxTotalTokens,
      maxUncachedTokens: ov.maxUncachedTokens ?? this.cfg.budgetMaxUncachedTokens,
    };
  }

  checkBudgets(c, nowMs) {
    const lim = this.effectiveLimits(c);
    const activeMin = this.liveActiveMs(c, nowMs) / 60_000;
    const noProgressMin = (this.liveActiveMs(c, nowMs) - c.progressAnchorMs) / 60_000;

    if (lim.maxInvocations > 0 && c.invocations >= lim.maxInvocations) {
      return this.pauseConv(c, 'budget_invocations', `单会话调用轮数达到上限 (${c.invocations}/${lim.maxInvocations})`, nowMs);
    }
    if (lim.maxActiveMin > 0 && activeMin >= lim.maxActiveMin) {
      return this.pauseConv(c, 'budget_active_min', `单会话活跃时长达到上限 (${activeMin.toFixed(1)}/${lim.maxActiveMin} 分钟)`, nowMs);
    }
    if (lim.maxTotalTokens > 0 && c.totalTokens >= lim.maxTotalTokens) {
      return this.pauseConv(c, 'budget_total_tokens', `单会话总 Token 达到上限 (${c.totalTokens})`, nowMs);
    }
    if (lim.maxUncachedTokens > 0 && c.uncachedTokens >= lim.maxUncachedTokens) {
      return this.pauseConv(c, 'budget_uncached_tokens', `单会话未命中缓存 Token 达到上限 (${c.uncachedTokens})`, nowMs);
    }
    if (this.cfg.noProgressPauseMin > 0 && noProgressMin >= this.cfg.noProgressPauseMin && c.invocationsSinceProgress >= 20) {
      return this.pauseConv(c, 'no_progress', `连续 ${noProgressMin.toFixed(1)} 分钟（${c.invocationsSinceProgress} 轮）无文件修改或新进展`, nowMs);
    }
    return { action: BEHAVIOR_NONE, reason: '', metric: '' };
  }

  pauseConv(c, metric, reason, nowMs) {
    this.closeTurn(c, nowMs);
    c.paused = true;
    c.pauseMetric = metric;
    c.pauseReason = reason;
    c.pausedAt = new Date(nowMs).toISOString();
    return { action: BEHAVIOR_PAUSE, reason, metric, pausedAt: c.pausedAt };
  }

  onInvocationStart(convId, nowMs = Date.now()) {
    if (!this.cfg.enabled || !convId) return { action: BEHAVIOR_NONE };
    const c = this.getOrCreate(convId);
    if (c.inFlight) this.closeTurn(c, nowMs);
    if (c.paused) return { action: BEHAVIOR_PAUSE, reason: c.pauseReason, metric: c.pauseMetric, pausedAt: c.pausedAt };

    c.invocations += 1;
    c.invocationsSinceProgress += 1;
    c.inFlight = true;
    c.inFlightSince = nowMs;
    const dec = this.checkBudgets(c, nowMs);
    if (dec.action === BEHAVIOR_PAUSE) {
      c.inFlight = false;
      c.inFlightSince = 0;
    }
    return dec;
  }

  onStop(convId, nowMs = Date.now()) {
    if (!convId) return;
    const c = this.convs.get(convId);
    if (c) this.closeTurn(c, nowMs);
  }

  onTokens(convId, totalTokens, uncachedTokens, nowMs = Date.now()) {
    if (!this.cfg.enabled || !convId) return { action: BEHAVIOR_NONE };
    const c = this.getOrCreate(convId);
    c.totalTokens += Math.max(0, totalTokens || 0);
    c.uncachedTokens += Math.max(0, uncachedTokens || 0);
    if (c.paused) return { action: BEHAVIOR_PAUSE, reason: c.pauseReason, metric: c.pauseMetric };
    return this.checkBudgets(c, nowMs);
  }

  onToolUse(convId, toolName, args, nowMs = Date.now()) {
    if (!this.cfg.enabled || !convId || !toolName) return { action: BEHAVIOR_NONE };
    const c = this.getOrCreate(convId);
    if (c.paused) return { action: BEHAVIOR_PAUSE, reason: c.pauseReason, metric: c.pauseMetric };

    const fp = canonicalToolHash(toolName, args);

    // Track meaningful progress (edits or novel shell commands)
    if (PROGRESS_TOOLS.has(toolName)) {
      c.progressAnchorMs = this.liveActiveMs(c, nowMs);
      c.invocationsSinceProgress = 0;
    } else if ((toolName === 'run_command' || toolName === 'mcp_agy-fast_fast_run_checks') && !c.seenCmds.has(fp)) {
      c.seenCmds.add(fp);
      c.progressAnchorMs = this.liveActiveMs(c, nowMs);
      c.invocationsSinceProgress = 0;
    }

    const askWinMs = this.cfg.repeatToolAskWindowSec * 1000;
    const warnWinMs = this.cfg.repeatToolWarnWindowSec * 1000;
    const maxWinMs = Math.max(askWinMs, warnWinMs);
    if (maxWinMs > 0) {
      const list = (c.toolCalls.get(fp) || []).filter((t) => {
        const d = nowMs - t;
        return d >= 0 && d < maxWinMs;
      });
      list.push(nowMs);
      c.toolCalls.set(fp, list);

      if (list.length <= 1) {
        c.toolStreaks.set(fp, 1);
        c.toolLastAskStreak.delete(fp);
        c.toolLastWarnStreak.delete(fp);
      } else {
        c.toolStreaks.set(fp, (c.toolStreaks.get(fp) || 0) + 1);
      }
      const streak = c.toolStreaks.get(fp);

      if (this.cfg.repeatToolAskCount > 0 && askWinMs > 0) {
        const askCount = list.filter((t) => {
          const d = nowMs - t;
          return d >= 0 && d < askWinMs;
        }).length;
        if (askCount >= this.cfg.repeatToolAskCount) {
          const lastAsk = c.toolLastAskStreak.get(fp) || 0;
          if (lastAsk === 0) {
            c.toolStreaks.set(fp, askCount);
            c.toolLastAskStreak.set(fp, askCount);
            return {
              action: BEHAVIOR_FORCE_ASK,
              metric: 'repeat_tool_ask',
              count: askCount,
              reason: `[Watchdog] ${this.cfg.repeatToolAskWindowSec}s 内已连续 ${askCount} 次重复调用相同工具 (${toolName})，请确认是否继续。`,
            };
          }
          if (streak - lastAsk >= this.cfg.repeatToolAskCount) {
            c.toolLastAskStreak.set(fp, streak);
            return {
              action: BEHAVIOR_FORCE_ASK,
              metric: 'repeat_tool_ask',
              count: streak,
              reason: `[Watchdog] ${this.cfg.repeatToolAskWindowSec}s 内已连续 ${streak} 次重复调用相同工具 (${toolName})，请确认是否继续。`,
            };
          }
          return { action: BEHAVIOR_NONE };
        }
      }

      if (this.cfg.repeatToolWarnCount > 0 && warnWinMs > 0) {
        const warnCount = list.filter((t) => {
          const d = nowMs - t;
          return d >= 0 && d < warnWinMs;
        }).length;
        if (warnCount >= this.cfg.repeatToolWarnCount) {
          const lastWarn = c.toolLastWarnStreak.get(fp) || 0;
          if (lastWarn === 0) {
            c.toolLastWarnStreak.set(fp, streak);
            return {
              action: BEHAVIOR_WARN,
              metric: 'repeat_tool_warn',
              count: warnCount,
              reason: `[Watchdog 预警] ${this.cfg.repeatToolWarnWindowSec}s 内已重复调用 ${toolName} ${warnCount} 次。`,
            };
          }
          if (streak - lastWarn >= this.cfg.repeatToolWarnCount) {
            c.toolLastWarnStreak.set(fp, streak);
            return {
              action: BEHAVIOR_WARN,
              metric: 'repeat_tool_warn',
              count: streak,
              reason: `[Watchdog 预警] ${this.cfg.repeatToolWarnWindowSec}s 内已重复调用 ${toolName} ${streak} 次。`,
            };
          }
        }
      }
    }
    return { action: BEHAVIOR_NONE };
  }

  resumeConversation(convId, grantExtraBudget = true, nowMs = Date.now()) {
    const c = this.getOrCreate(convId);
    c.paused = false;
    c.pauseReason = '';
    c.pauseMetric = '';
    c.pausedAt = '';
    c.progressAnchorMs = this.liveActiveMs(c, nowMs);
    c.invocationsSinceProgress = 0;
    c.toolCalls.clear();
    c.toolStreaks.clear();
    c.toolLastAskStreak.clear();
    c.toolLastWarnStreak.clear();
    if (grantExtraBudget) {
      const ratio = this.cfg.budgetExtendRatio ?? 0.5;
      const lim = this.effectiveLimits(c);
      c.override = {
        maxActiveMin: lim.maxActiveMin > 0 ? Math.ceil(lim.maxActiveMin + this.cfg.budgetMaxActiveMin * ratio) : 0,
        maxInvocations: lim.maxInvocations > 0 ? Math.ceil(lim.maxInvocations + this.cfg.budgetMaxInvocations * ratio) : 0,
        maxTotalTokens: lim.maxTotalTokens > 0 ? Math.ceil(lim.maxTotalTokens + this.cfg.budgetMaxTotalTokens * ratio) : 0,
        maxUncachedTokens: lim.maxUncachedTokens > 0 ? Math.ceil(lim.maxUncachedTokens + this.cfg.budgetMaxUncachedTokens * ratio) : 0,
        noProgressResetAt: new Date(nowMs).toISOString(),
      };
    }
    return c.override;
  }

  tick(nowMs = Date.now()) {
    const pausedDecisions = [];
    for (const [convId, c] of this.convs.entries()) {
      if (c.inFlight && c.inFlightSince && nowMs - c.inFlightSince >= DEFAULT_LEASE_TTL_MS) {
        this.closeTurn(c, nowMs);
      }
      if (!this.cfg.enabled || c.paused || !c.inFlight) continue;
      const dec = this.checkBudgets(c, nowMs);
      if (dec.action === BEHAVIOR_PAUSE) {
        pausedDecisions.push({ convId, decision: dec });
      }
    }
    return pausedDecisions;
  }

  summary(nowMs = Date.now()) {
    const out = {};
    for (const [convId, c] of this.convs.entries()) {
      out[convId] = {
        paused: c.paused,
        pauseReason: c.pauseReason,
        invocations: c.invocations,
        activeMin: Number((this.liveActiveMs(c, nowMs) / 60_000).toFixed(2)),
        totalTokens: c.totalTokens,
        uncachedTokens: c.uncachedTokens,
      };
    }
    return out;
  }
}
