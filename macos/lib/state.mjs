import fs from 'node:fs';
import path from 'node:path';

export const STATE_NORMAL = 'NORMAL';
export const STATE_DEGRADED = 'DEGRADED';
export const STATE_TRIPPED = 'TRIPPED';

export function defaultState() {
  return {
    version: 1,
    globalState: STATE_NORMAL,
    tripId: '',
    tripCategory: '',
    tripReason: '',
    trippedAt: '',
    degradedSince: '',
    recentFaults: [],
    pausedConversations: {},
    conversationOverrides: {},
    updatedAt: new Date().toISOString(),
  };
}

export function loadState(statePath) {
  try {
    if (!fs.existsSync(statePath)) return defaultState();
    const raw = JSON.parse(fs.readFileSync(statePath, 'utf8'));
    return {
      ...defaultState(),
      ...raw,
      recentFaults: Array.isArray(raw.recentFaults) ? raw.recentFaults : [],
      pausedConversations: raw.pausedConversations && typeof raw.pausedConversations === 'object' ? raw.pausedConversations : {},
      conversationOverrides: raw.conversationOverrides && typeof raw.conversationOverrides === 'object' ? raw.conversationOverrides : {},
    };
  } catch {
    return defaultState();
  }
}

function ensurePrivateDir(dirPath) {
  fs.mkdirSync(dirPath, { recursive: true, mode: 0o700 });
  try { fs.chmodSync(dirPath, 0o700); } catch { /* ignore */ }
}

export function saveStateAtomic(statePath, state) {
  ensurePrivateDir(path.dirname(statePath));
  const payload = { ...state, updatedAt: new Date().toISOString() };
  const tmpPath = `${statePath}.tmp.${process.pid}.${Date.now()}`;
  fs.writeFileSync(tmpPath, JSON.stringify(payload, null, 2) + '\n', { mode: 0o600 });
  fs.renameSync(tmpPath, statePath);
  return payload;
}

export function writeIncidentSnapshot(incidentsDir, incident) {
  ensurePrivateDir(incidentsDir);
  const safeId = (incident.tripId || `incident-${Date.now()}`).replace(/[^a-zA-Z0-9._-]/g, '_');
  const filePath = path.join(incidentsDir, `${safeId}.json`);
  const tmpPath = `${filePath}.tmp.${process.pid}`;
  fs.writeFileSync(tmpPath, JSON.stringify(incident, null, 2) + '\n', { mode: 0o600 });
  fs.renameSync(tmpPath, filePath);
  return filePath;
}
