import { STATE_NORMAL, STATE_DEGRADED, STATE_TRIPPED } from './state.mjs';

export const CATEGORY_NETWORK_RECURRENCE = 'NETWORK_RECURRENCE';
export const CATEGORY_NETWORK_CONSECUTIVE = 'NETWORK_CONSECUTIVE';
export const CATEGORY_FATAL_AUTH = 'FATAL_AUTH';
export const CATEGORY_FATAL_QUOTA = 'FATAL_QUOTA';
export const CATEGORY_MANUAL_EMERGENCY = 'MANUAL_EMERGENCY';

let tripSeq = 0;
function nextTripId(nowMs) {
  tripSeq += 1;
  const d = new Date(nowMs);
  const stamp = d.toISOString().replace(/[-:T.Z]/g, '').slice(0, 14);
  return `WD-${stamp}-${String(tripSeq).padStart(3, '0')}`;
}

export class NetworkBreaker {
  constructor(cfg) {
    this.cfg = cfg;
    this.state = STATE_NORMAL;
    this.tripId = '';
    this.tripCategory = '';
    this.tripReason = '';
    this.trippedAt = '';
    this.degradedSince = 0;
    this.lastAcceptedAt = 0;
    this.lastFaultAt = 0;
    this.hasSuccessInDegraded = false;
    this.shortFaults = [];
    this.consecFaults = [];
    this.recentFaults = [];
    this.convMaxAttempt = new Map();
  }

  restoreState(st) {
    this.resetTransient();
    this.tripId = '';
    this.tripCategory = '';
    this.tripReason = '';
    this.trippedAt = '';
    if (st.globalState === STATE_TRIPPED) {
      this.state = STATE_TRIPPED;
      this.tripId = st.tripId || nextTripId(Date.now());
      this.tripCategory = st.tripCategory || CATEGORY_MANUAL_EMERGENCY;
      this.tripReason = st.tripReason || '已锁定';
      this.trippedAt = st.trippedAt || new Date().toISOString();
      this.recentFaults = [...(st.recentFaults || [])];
    } else if (st.globalState === STATE_DEGRADED) {
      this.state = STATE_DEGRADED;
      this.recentFaults = [...(st.recentFaults || [])];
      const degTs = st.degradedSince ? Date.parse(st.degradedSince) : NaN;
      if (Number.isFinite(degTs)) {
        this.degradedSince = degTs;
      }
      for (const rec of this.recentFaults) {
        const ts = Date.parse(rec.at);
        if (!Number.isNaN(ts)) {
          this.shortFaults.push({ at: ts, rec });
          this.consecFaults.push({ at: ts, rec });
          if (!this.degradedSince || ts < this.degradedSince) this.degradedSince = ts;
          if (ts > this.lastFaultAt) {
            this.lastFaultAt = ts;
            this.lastAcceptedAt = ts;
          }
        }
      }
      const nowMs = Date.now();
      this.prune(nowMs);
      if (!this.degradedSince) this.degradedSince = nowMs;
      if (!this.lastFaultAt) this.lastFaultAt = this.degradedSince;
    } else {
      this.state = STATE_NORMAL;
    }
  }

  resetTransient() {
    this.degradedSince = 0;
    this.lastAcceptedAt = 0;
    this.lastFaultAt = 0;
    this.hasSuccessInDegraded = false;
    this.shortFaults = [];
    this.consecFaults = [];
    this.convMaxAttempt.clear();
  }

  snapshot() {
    return {
      globalState: this.state,
      tripId: this.tripId,
      tripCategory: this.tripCategory,
      tripReason: this.tripReason,
      trippedAt: this.trippedAt,
      degradedSince: this.degradedSince ? new Date(this.degradedSince).toISOString() : '',
      recentFaults: this.recentFaults.slice(-20),
    };
  }

  prune(nowMs) {
    const shortCut = nowMs - this.cfg.shortWindowSec * 1000;
    const consecCut = nowMs - this.cfg.consecutiveWindowSec * 1000;
    this.shortFaults = this.shortFaults.filter((f) => f.at >= shortCut);
    this.consecFaults = this.consecFaults.filter((f) => f.at >= consecCut);
  }

  tripNow(category, reason, nowMs = Date.now()) {
    const from = this.state;
    if (this.state === STATE_TRIPPED) {
      return { from, to: STATE_TRIPPED, changed: false, tripId: this.tripId, category: this.tripCategory, reason: this.tripReason };
    }
    this.state = STATE_TRIPPED;
    this.tripId = nextTripId(nowMs);
    this.tripCategory = category;
    this.tripReason = reason;
    this.trippedAt = new Date(nowMs).toISOString();
    return {
      from,
      to: STATE_TRIPPED,
      changed: true,
      tripId: this.tripId,
      category,
      reason,
      trippedAt: this.trippedAt,
      faults: this.recentFaults.slice(-20),
    };
  }

  recordFault({ source, kind, convId = '', attemptNum = 0, message = '', atMs = Date.now() }) {
    if (this.state === STATE_TRIPPED) {
      return { from: STATE_TRIPPED, to: STATE_TRIPPED, changed: false, coalesced: true };
    }

    const rec = {
      at: new Date(atMs).toISOString(),
      source,
      kind,
      convId,
      attemptNum,
      message: String(message || '').slice(0, 300),
    };

    // Domain B: zero-tolerance fatal auth / quota errors trip immediately
    if (kind === 'FATAL_AUTH' || kind === 'FATAL_QUOTA') {
      this.recentFaults.push(rec);
      if (this.recentFaults.length > 50) this.recentFaults.shift();
      const cat = kind === 'FATAL_AUTH' ? CATEGORY_FATAL_AUTH : CATEGORY_FATAL_QUOTA;
      const reason = kind === 'FATAL_AUTH'
        ? `检测到认证失效 (401/403): ${rec.message}`
        : `检测到额度/速率耗尽 (429): ${rec.message}`;
      return this.tripNow(cat, reason, atMs);
    }

    // Domain A: network fault with sliding-window coalescing & attempt escalation
    this.prune(atMs);
    const coalesceMs = this.cfg.faultCoalesceSec * 1000;
    const withinCoalesce = this.lastAcceptedAt > 0 && Math.abs(atMs - this.lastAcceptedAt) < coalesceMs;
    if (convId && attemptNum === 1 && !withinCoalesce) {
      this.convMaxAttempt.delete(convId);
    }
    const prevAttempt = convId ? (this.convMaxAttempt.get(convId) || 0) : 0;
    const isAttemptEscalation = convId && attemptNum > prevAttempt && prevAttempt > 0;
    const isSustainedProbe = source === 'probe_sustained';

    if (!isAttemptEscalation && !isSustainedProbe && withinCoalesce) {
      return { from: this.state, to: this.state, changed: false, coalesced: true };
    }

    if (convId && attemptNum > prevAttempt) {
      this.convMaxAttempt.set(convId, attemptNum);
    }
    if (atMs >= this.lastAcceptedAt) {
      this.lastAcceptedAt = atMs;
    }
    if (atMs >= this.lastFaultAt) {
      this.lastFaultAt = atMs;
    }
    this.hasSuccessInDegraded = false;
    this.shortFaults.push({ at: atMs, rec });
    this.consecFaults.push({ at: atMs, rec });
    this.recentFaults.push(rec);
    if (this.recentFaults.length > 50) this.recentFaults.shift();

    if (isSustainedProbe) {
      return this.tripNow(
        CATEGORY_NETWORK_CONSECUTIVE,
        `主动网络探针连续失败: ${rec.message}`,
        atMs
      );
    }

    if (this.shortFaults.length >= this.cfg.shortWindowMaxFaults) {
      return this.tripNow(
        CATEGORY_NETWORK_RECURRENCE,
        `${this.cfg.shortWindowSec}s 内发生 ${this.shortFaults.length} 次独立网络故障: ${rec.message}`,
        atMs
      );
    }

    if (this.consecFaults.length >= this.cfg.consecutiveMaxFaults) {
      return this.tripNow(
        CATEGORY_NETWORK_CONSECUTIVE,
        `${this.cfg.consecutiveWindowSec}s 内发生 ${this.consecFaults.length} 次连续网络故障: ${rec.message}`,
        atMs
      );
    }

    const from = this.state;
    this.state = STATE_DEGRADED;
    if (!this.degradedSince) this.degradedSince = atMs;
    return {
      from,
      to: STATE_DEGRADED,
      changed: from !== STATE_DEGRADED,
      coalesced: false,
      reason: `首次网络波动观察中: ${rec.message}`,
    };
  }

  recordSuccess(convId = '', atMs = Date.now()) {
    if (convId) this.convMaxAttempt.delete(convId);
    if (this.state === STATE_TRIPPED) {
      return { from: STATE_TRIPPED, to: STATE_TRIPPED, changed: false };
    }
    this.consecFaults = [];
    if (this.state === STATE_DEGRADED) {
      this.hasSuccessInDegraded = true;
      return this.tick(atMs);
    }
    return { from: STATE_NORMAL, to: STATE_NORMAL, changed: false };
  }

  tick(nowMs = Date.now()) {
    if (this.state !== STATE_DEGRADED) {
      return { from: this.state, to: this.state, changed: false };
    }
    this.prune(nowMs);
    const quietMs = this.cfg.healQuietSec * 1000;
    if (this.hasSuccessInDegraded && this.lastFaultAt > 0 && nowMs - this.lastFaultAt >= quietMs) {
      this.state = STATE_NORMAL;
      this.resetTransient();
      return { from: STATE_DEGRADED, to: STATE_NORMAL, changed: true, reason: '连续静默且存在成功轮次，自动恢复 NORMAL' };
    }
    return { from: STATE_DEGRADED, to: STATE_DEGRADED, changed: false };
  }

  manualTrip(reason = '用户手动触发紧急熔断', nowMs = Date.now()) {
    return this.tripNow(CATEGORY_MANUAL_EMERGENCY, reason, nowMs);
  }

  unlock() {
    const from = this.state;
    this.state = STATE_NORMAL;
    this.tripId = '';
    this.tripCategory = '';
    this.tripReason = '';
    this.trippedAt = '';
    this.resetTransient();
    this.recentFaults = [];
    return { from, to: STATE_NORMAL, changed: from !== STATE_NORMAL };
  }
}
