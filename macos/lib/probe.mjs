import { execFile } from 'node:child_process';
import http from 'node:http';
import https from 'node:https';
import tls from 'node:tls';

export function readMacProxy() {
  return new Promise((resolve) => {
    const envProxy = process.env.HTTPS_PROXY || process.env.https_proxy || process.env.ALL_PROXY || process.env.all_proxy;
    if (envProxy) {
      try {
        const u = new URL(envProxy);
        return resolve({ host: u.hostname, port: Number(u.port || 8080), type: u.protocol.replace(':', '') });
      } catch { /* fall through */ }
    }
    execFile('/usr/sbin/scutil', ['--proxy'], { timeout: 2000 }, (err, stdout) => {
      if (err || !stdout) return resolve(null);
      const httpsEnabled = /HTTPSEnable\s*:\s*1/.test(stdout);
      const httpEnabled = /HTTPEnable\s*:\s*1/.test(stdout);
      if (httpsEnabled) {
        const h = stdout.match(/HTTPSProxy\s*:\s*(\S+)/);
        const p = stdout.match(/HTTPSPort\s*:\s*(\d+)/);
        if (h && p) return resolve({ host: h[1], port: Number(p[1]), type: 'http' });
      }
      if (httpEnabled) {
        const h = stdout.match(/HTTPProxy\s*:\s*(\S+)/);
        const p = stdout.match(/HTTPPort\s*:\s*(\d+)/);
        if (h && p) return resolve({ host: h[1], port: Number(p[1]), type: 'http' });
      }
      resolve(null);
    });
  });
}

function probeSingleDirect(targetUrl, timeoutMs) {
  return new Promise((resolve) => {
    const u = new URL(targetUrl);
    const req = https.request(
      { hostname: u.hostname, port: u.port || 443, path: u.pathname || '/', method: 'HEAD', timeout: timeoutMs },
      (res) => {
        res.resume();
        resolve({ reachable: true, statusCode: res.statusCode, endpoint: targetUrl });
      }
    );
    req.on('timeout', () => {
      req.destroy();
      resolve({ reachable: false, error: `timeout (${timeoutMs}ms)`, endpoint: targetUrl });
    });
    req.on('error', (err) => {
      resolve({ reachable: false, error: err.code || err.message, endpoint: targetUrl });
    });
    req.end();
  });
}

function probeSingleViaHttpProxy(targetUrl, proxy, timeoutMs) {
  return new Promise((resolve) => {
    const u = new URL(targetUrl);
    const targetPort = Number(u.port || 443);
    let settled = false;
    const done = (res) => {
      if (!settled) {
        settled = true;
        resolve(res);
      }
    };
    const timer = setTimeout(() => {
      done({ reachable: false, error: `proxy timeout (${timeoutMs}ms)`, endpoint: targetUrl });
    }, timeoutMs);

    const req = http.request({
      host: proxy.host,
      port: proxy.port,
      method: 'CONNECT',
      path: `${u.hostname}:${targetPort}`,
    });
    req.on('connect', (res, socket) => {
      if (res.statusCode !== 200) {
        socket.destroy();
        clearTimeout(timer);
        return done({ reachable: false, error: `proxy CONNECT ${res.statusCode}`, endpoint: targetUrl });
      }
      const tlsSock = tls.connect({ socket, servername: u.hostname }, () => {
        tlsSock.end();
        clearTimeout(timer);
        done({ reachable: true, viaProxy: `${proxy.host}:${proxy.port}`, endpoint: targetUrl });
      });
      tlsSock.on('error', (err) => {
        clearTimeout(timer);
        done({ reachable: false, error: `TLS via proxy: ${err.code || err.message}`, endpoint: targetUrl });
      });
    });
    req.on('error', (err) => {
      clearTimeout(timer);
      done({ reachable: false, error: `proxy error: ${err.code || err.message}`, endpoint: targetUrl });
    });
    req.end();
  });
}

export async function runConnectivityProbe(endpoints, timeoutSec = 6) {
  const timeoutMs = Math.max(1000, timeoutSec * 1000);
  const proxy = await readMacProxy();
  const errors = [];
  for (const ep of endpoints) {
    const res = proxy && (proxy.type === 'http' || proxy.type === 'https')
      ? await probeSingleViaHttpProxy(ep, proxy, timeoutMs)
      : await probeSingleDirect(ep, timeoutMs);
    if (res.reachable) {
      return { reachable: true, checkedAt: new Date().toISOString(), endpoint: ep, proxy: proxy ? `${proxy.host}:${proxy.port}` : null };
    }
    errors.push(`${ep}: ${res.error}`);
  }
  return {
    reachable: false,
    checkedAt: new Date().toISOString(),
    errorSummary: errors.join('; '),
    proxy: proxy ? `${proxy.host}:${proxy.port}` : null,
  };
}
