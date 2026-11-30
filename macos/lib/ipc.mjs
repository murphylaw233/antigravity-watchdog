import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';

export function startIpcServer(socketPath, onMessage) {
  fs.mkdirSync(path.dirname(socketPath), { recursive: true });
  try {
    if (fs.existsSync(socketPath)) fs.unlinkSync(socketPath);
  } catch { /* ignore */ }

  const server = net.createServer((conn) => {
    let buf = '';
    conn.setEncoding('utf8');
    conn.on('data', (chunk) => {
      buf += chunk;
      let idx;
      while ((idx = buf.indexOf('\n')) !== -1) {
        const line = buf.slice(0, idx).trim();
        buf = buf.slice(idx + 1);
        if (!line) continue;
        let msg;
        try {
          msg = JSON.parse(line);
        } catch {
          conn.write(JSON.stringify({ ok: false, error: 'invalid_json' }) + '\n');
          continue;
        }
        Promise.resolve(onMessage(msg))
          .then((reply) => {
            if (!conn.destroyed) conn.write(JSON.stringify(reply) + '\n');
          })
          .catch((err) => {
            if (!conn.destroyed) conn.write(JSON.stringify({ ok: false, error: String(err) }) + '\n');
          });
      }
    });
    conn.on('error', () => {});
  });

  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(socketPath, () => {
      try { fs.chmodSync(socketPath, 0o600); } catch { /* ignore */ }
      resolve(server);
    });
  });
}

export function callIpc(socketPath, msg, timeoutMs = 1500) {
  return new Promise((resolve, reject) => {
    const conn = net.createConnection(socketPath);
    let buf = '';
    let settled = false;
    const finish = (err, val) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      conn.destroy();
      if (err) reject(err);
      else resolve(val);
    };

    const timer = setTimeout(() => finish(new Error('ipc_timeout')), timeoutMs);
    conn.setEncoding('utf8');
    conn.on('connect', () => {
      conn.write(JSON.stringify(msg) + '\n');
    });
    conn.on('data', (chunk) => {
      buf += chunk;
      const idx = buf.indexOf('\n');
      if (idx !== -1) {
        const line = buf.slice(0, idx).trim();
        try {
          finish(null, JSON.parse(line));
        } catch (err) {
          finish(err);
        }
      }
    });
    conn.on('error', (err) => finish(err));
    conn.on('end', () => finish(new Error('ipc_eof')));
  });
}
