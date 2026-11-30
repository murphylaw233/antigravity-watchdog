import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

export function getDataDir() {
  return process.env.WATCHDOG_DATA_DIR || path.join(os.homedir(), '.antigravity-watchdog-mac');
}

export function getPaths(dataDir = getDataDir()) {
  return {
    dataDir,
    configPath: path.join(dataDir, 'config.json'),
    statePath: path.join(dataDir, 'state.json'),
    socketPath: path.join(dataDir, 'watchdog.sock'),
    pidPath: path.join(dataDir, 'watchdog.pid'),
    incidentsDir: path.join(dataDir, 'incidents'),
    logPath: path.join(dataDir, 'watchdog.log'),
  };
}

export function defaultConfig() {
  return {
    version: 1,
    geminiRoot: path.join(os.homedir(), '.gemini'),
    probe: {
      enabled: true,
      endpoints: [
        'https://generativelanguage.googleapis.com',
        'https://antigravity.google',
      ],
      activeIntervalSec: 10,
      idleIntervalSec: 60,
      timeoutSec: 6,
      onlyWhenActive: true,
      wakeGraceSec: 45,
      wakeJumpThresholdSec: 15,
    },
    networkBreaker: {
      faultCoalesceSec: 10,
      probeSustainedFailCount: 3,
      shortWindowSec: 120,
      shortWindowMaxFaults: 2,
      consecutiveWindowSec: 300,
      consecutiveMaxFaults: 3,
      healQuietSec: 120,
    },
    behaviorGuard: {
      enabled: false,
      repeatToolWarnCount: 0,
      repeatToolWarnWindowSec: 60,
      repeatToolAskCount: 10,
      repeatToolAskWindowSec: 300,
      noProgressWarnMin: 15,
      noProgressPauseMin: 25,
      budgetMaxActiveMin: 45,
      budgetMaxInvocations: 80,
      budgetMaxTotalTokens: 50_000_000,
      budgetMaxUncachedTokens: 5_000_000,
      budgetExtendRatio: 0.5,
    },
  };
}

const FORBIDDEN_KEYS = new Set(['__proto__', 'constructor', 'prototype']);

function deepMerge(base, override) {
  if (!override || typeof override !== 'object') return base;
  const out = { ...base };
  for (const [k, v] of Object.entries(override)) {
    if (FORBIDDEN_KEYS.has(k)) continue;
    if (v && typeof v === 'object' && !Array.isArray(v) && base[k] && typeof base[k] === 'object' && !Array.isArray(base[k])) {
      out[k] = deepMerge(base[k], v);
    } else {
      out[k] = v;
    }
  }
  return out;
}

function ensurePrivateDir(dirPath) {
  fs.mkdirSync(dirPath, { recursive: true, mode: 0o700 });
  try { fs.chmodSync(dirPath, 0o700); } catch { /* ignore */ }
}

export function saveConfigAtomic(configPath, cfg) {
  ensurePrivateDir(path.dirname(configPath));
  const tmp = `${configPath}.tmp.${process.pid}.${Date.now()}`;
  fs.writeFileSync(tmp, JSON.stringify(cfg, null, 2) + '\n', { mode: 0o600 });
  fs.renameSync(tmp, configPath);
}

export function loadConfig(configPath) {
  const def = defaultConfig();
  try {
    if (!fs.existsSync(configPath)) {
      saveConfigAtomic(configPath, def);
      return def;
    }
    const raw = JSON.parse(fs.readFileSync(configPath, 'utf8'));
    return deepMerge(def, raw);
  } catch {
    return def;
  }
}
