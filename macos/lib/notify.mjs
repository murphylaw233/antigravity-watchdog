import { execFile } from 'node:child_process';

function escapeAppleScript(str) {
  return String(str || '').replace(/\\/g, '\\\\').replace(/"/g, '\\"').replace(/\r?\n/g, ' ');
}

export function notifyMac(title, message, sound = '') {
  if (process.env.WATCHDOG_NO_NOTIFY === '1') return;
  const t = escapeAppleScript(title);
  const m = escapeAppleScript(message);
  const soundClause = sound ? ` sound name "${escapeAppleScript(sound)}"` : '';
  const script = `display notification "${m}" with title "${t}"${soundClause}`;
  try {
    execFile('/usr/bin/osascript', ['-e', script], { timeout: 2000 }, () => {});
  } catch { /* ignore */ }
}
