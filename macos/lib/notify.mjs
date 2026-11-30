import { execFile } from 'node:child_process';

function sanitizeAlertText(str) {
  return String(str || '').replace(/[\r\n\0]+/g, ' ').trim();
}

export function notifyMac(title, message, sound = '') {
  if (process.env.WATCHDOG_NO_NOTIFY === '1') return;
  const t = sanitizeAlertText(title);
  const m = sanitizeAlertText(message);
  const s = sanitizeAlertText(sound);
  const args = s
    ? ['-e', 'on run argv\ndisplay notification (item 2 of argv) with title (item 1 of argv) sound name (item 3 of argv)\nend run', '--', t, m, s]
    : ['-e', 'on run argv\ndisplay notification (item 2 of argv) with title (item 1 of argv)\nend run', '--', t, m];
  try {
    execFile('/usr/bin/osascript', args, { timeout: 2000 }, () => {});
  } catch { /* ignore */ }
}
