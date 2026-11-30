import { execFile } from 'node:child_process';
import http from 'node:http';
import https from 'node:https';
import net from 'node:net';
import tls from 'node:tls';

export function parseProxyUrl(raw) {
  const trimmed = String(raw || '').trim();
  if (!trimmed) return null;
  const candidate = trimmed.includes('://') ? trimmed : `http://${trimmed}`;
  try {
    const u = new URL(candidate);
    if (!u.hostname) return null;
    const proto = u.protocol.replace(':', '').toLowerCase();
    let type = 'http';
    if (proto === 'https') type = 'https';
    else if (proto === 'socks5' || proto === 'socks5h' || proto === 'socks') type = 'socks5';
    const defaultPort = type === 'socks5' ? 1080 : (type === 'https' ? 443 : 8080);
    return {
      host: u.hostname,
      port: Number(u.port || defaultPort),
      type,
      username: u.username ? decodeURIComponent(u.username) : '',
      password: u.password ? decodeURIComponent(u.password) : '',
    };
  } catch {
    return null;
  }
}

export function readMacProxy() {
  return new Promise((resolve) => {
    const envProxy = process.env.HTTPS_PROXY || process.env.https_proxy || process.env.ALL_PROXY || process.env.all_proxy;
    if (envProxy) {
      const parsed = parseProxyUrl(envProxy);
      if (parsed) return resolve(parsed);
    }
    execFile('/usr/sbin/scutil', ['--proxy'], { timeout: 2000 }, (err, stdout) => {
      if (err || !stdout) return resolve(null);
      if (/HTTPSEnable\s*:\s*1/.test(stdout)) {
        const h = stdout.match(/HTTPSProxy\s*:\s*(\S+)/);
        const p = stdout.match(/HTTPSPort\s*:\s*(\d+)/);
        if (h && p) return resolve({ host: h[1], port: Number(p[1]), type: 'http', username: '', password: '' });
      }
      if (/HTTPEnable\s*:\s*1/.test(stdout)) {
        const h = stdout.match(/HTTPProxy\s*:\s*(\S+)/);
        const p = stdout.match(/HTTPPort\s*:\s*(\d+)/);
        if (h && p) return resolve({ host: h[1], port: Number(p[1]), type: 'http', username: '', password: '' });
      }
      if (/SOCKSEnable\s*:\s*1/.test(stdout)) {
        const h = stdout.match(/SOCKSProxy\s*:\s*(\S+)/);
        const p = stdout.match(/SOCKSPort\s*:\s*(\d+)/);
        if (h && p) return resolve({ host: h[1], port: Number(p[1]), type: 'socks5', username: '', password: '' });
      }
      if (/ProxyAutoConfigEnable\s*:\s*1/.test(stdout)) {
        return resolve({ type: 'pac', host: 'PAC', port: 0 });
      }
      resolve(null);
    });
  });
}

function probeSingleDirect(targetUrl, timeoutMs) {
  return new Promise((resolve) => {
    let u;
    try {
      u = new URL(targetUrl);
    } catch (err) {
      return resolve({ reachable: false, error: `invalid url: ${err.message}`, endpoint: targetUrl });
    }
    const isHttp = u.protocol === 'http:';
    const mod = isHttp ? http : https;
    const req = mod.request(
      {
        hostname: u.hostname,
        port: u.port || (isHttp ? 80 : 443),
        path: u.pathname || '/',
        method: 'HEAD',
        agent: false,
        timeout: timeoutMs,
      },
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
    let u;
    try {
      u = new URL(targetUrl);
    } catch (err) {
      return resolve({ reachable: false, error: `invalid url: ${err.message}`, endpoint: targetUrl });
    }
    const targetPort = Number(u.port || 443);
    let settled = false;
    let req = null;
    let rawSock = null;
    let tlsSock = null;
    const cleanup = () => {
      if (tlsSock && !tlsSock.destroyed) tlsSock.destroy();
      if (rawSock && !rawSock.destroyed) rawSock.destroy();
      if (req && !req.destroyed) req.destroy();
    };
    const done = (res) => {
      if (!settled) {
        settled = true;
        clearTimeout(timer);
        if (!res.reachable) cleanup();
        resolve(res);
      }
    };
    const timer = setTimeout(() => {
      done({ reachable: false, error: `proxy timeout (${timeoutMs}ms)`, endpoint: targetUrl });
    }, timeoutMs);

    const headers = {};
    if (proxy.username || proxy.password) {
      const token = Buffer.from(`${proxy.username || ''}:${proxy.password || ''}`).toString('base64');
      headers['Proxy-Authorization'] = `Basic ${token}`;
    }

    const proxyMod = proxy.type === 'https' ? https : http;
    req = proxyMod.request({
      host: proxy.host,
      port: proxy.port,
      method: 'CONNECT',
      path: `${u.hostname}:${targetPort}`,
      headers,
      agent: false,
    });
    req.on('connect', (res, socket) => {
      rawSock = socket;
      if (res.statusCode !== 200) {
        return done({ reachable: false, error: `proxy CONNECT ${res.statusCode}`, endpoint: targetUrl });
      }
      tlsSock = tls.connect({ socket, servername: u.hostname }, () => {
        tlsSock.end();
        done({ reachable: true, viaProxy: `${proxy.host}:${proxy.port}`, endpoint: targetUrl });
      });
      tlsSock.on('error', (err) => {
        done({ reachable: false, error: `TLS via proxy: ${err.code || err.message}`, endpoint: targetUrl });
      });
    });
    req.on('error', (err) => {
      done({ reachable: false, error: `proxy error: ${err.code || err.message}`, endpoint: targetUrl });
    });
    req.end();
  });
}

function probeSingleViaSocks5(targetUrl, proxy, timeoutMs) {
  return new Promise((resolve) => {
    let u;
    try {
      u = new URL(targetUrl);
    } catch (err) {
      return resolve({ reachable: false, error: `invalid url: ${err.message}`, endpoint: targetUrl });
    }
    const targetPort = Number(u.port || 443);
    const hostBuf = Buffer.from(u.hostname, 'utf8');
    if (hostBuf.length === 0 || hostBuf.length > 255) {
      return resolve({ reachable: false, error: 'invalid hostname for SOCKS5', endpoint: targetUrl });
    }

    let settled = false;
    let sock = null;
    let tlsSock = null;
    const cleanup = () => {
      if (tlsSock && !tlsSock.destroyed) tlsSock.destroy();
      if (sock && !sock.destroyed) sock.destroy();
    };
    const done = (res) => {
      if (!settled) {
        settled = true;
        clearTimeout(timer);
        if (!res.reachable) cleanup();
        resolve(res);
      }
    };
    const timer = setTimeout(() => {
      done({ reachable: false, error: `socks5 timeout (${timeoutMs}ms)`, endpoint: targetUrl });
    }, timeoutMs);

    const hasAuth = Boolean(proxy.username || proxy.password);
    let stage = 'greeting';
    let rx = Buffer.alloc(0);

    const sendConnect = () => {
      stage = 'connect';
      const req = Buffer.alloc(4 + 1 + hostBuf.length + 2);
      req[0] = 0x05; // VER
      req[1] = 0x01; // CONNECT
      req[2] = 0x00; // RSV
      req[3] = 0x03; // DOMAINNAME
      req[4] = hostBuf.length;
      hostBuf.copy(req, 5);
      req.writeUInt16BE(targetPort, 5 + hostBuf.length);
      sock.write(req);
    };

    sock = net.createConnection({ host: proxy.host, port: proxy.port }, () => {
      const methods = hasAuth ? [0x00, 0x02] : [0x00];
      sock.write(Buffer.from([0x05, methods.length, ...methods]));
    });

    const onData = (chunk) => {
      rx = Buffer.concat([rx, chunk]);
      if (stage === 'greeting') {
        if (rx.length < 2) return;
        const ver = rx[0];
        const method = rx[1];
        rx = rx.subarray(2);
        if (ver !== 0x05 || method === 0xff) {
          return done({ reachable: false, error: `socks5 rejected auth method (${method})`, endpoint: targetUrl });
        }
        if (method === 0x02) {
          stage = 'auth';
          const uBuf = Buffer.from(proxy.username || '', 'utf8').subarray(0, 255);
          const pBuf = Buffer.from(proxy.password || '', 'utf8').subarray(0, 255);
          const pkt = Buffer.alloc(3 + uBuf.length + pBuf.length);
          pkt[0] = 0x01;
          pkt[1] = uBuf.length;
          uBuf.copy(pkt, 2);
          pkt[2 + uBuf.length] = pBuf.length;
          pBuf.copy(pkt, 3 + uBuf.length);
          sock.write(pkt);
        } else {
          sendConnect();
        }
      }
      if (stage === 'auth') {
        if (rx.length < 2) return;
        const status = rx[1];
        rx = rx.subarray(2);
        if (status !== 0x00) {
          return done({ reachable: false, error: `socks5 auth failed (${status})`, endpoint: targetUrl });
        }
        sendConnect();
      }
      if (stage === 'connect') {
        if (rx.length < 4) return;
        const rep = rx[1];
        const atyp = rx[3];
        let need = 4;
        if (atyp === 0x01) need = 10;
        else if (atyp === 0x04) need = 22;
        else if (atyp === 0x03) {
          if (rx.length < 5) return;
          need = 5 + rx[4] + 2;
        }
        if (rx.length < need) return;
        if (rep !== 0x00) {
          return done({ reachable: false, error: `socks5 CONNECT failed (rep=${rep})`, endpoint: targetUrl });
        }
        stage = 'tls';
        sock.removeListener('data', onData);
        tlsSock = tls.connect({ socket: sock, servername: u.hostname }, () => {
          tlsSock.end();
          done({ reachable: true, viaProxy: `socks5://${proxy.host}:${proxy.port}`, endpoint: targetUrl });
        });
        tlsSock.on('error', (err) => {
          done({ reachable: false, error: `TLS via socks5: ${err.code || err.message}`, endpoint: targetUrl });
        });
      }
    };

    sock.on('data', onData);
    sock.on('error', (err) => {
      done({ reachable: false, error: `socks5 error: ${err.code || err.message}`, endpoint: targetUrl });
    });
  });
}

function probeEndpoint(ep, proxy, timeoutMs) {
  if (proxy && (proxy.type === 'http' || proxy.type === 'https')) {
    return probeSingleViaHttpProxy(ep, proxy, timeoutMs);
  }
  if (proxy && proxy.type === 'socks5') {
    return probeSingleViaSocks5(ep, proxy, timeoutMs);
  }
  return probeSingleDirect(ep, timeoutMs);
}

export async function runConnectivityProbe(endpoints, timeoutSec = 6) {
  const list = Array.isArray(endpoints) ? endpoints.filter(Boolean) : [];
  if (list.length === 0) {
    return { reachable: true, checkedAt: new Date().toISOString(), skipped: 'no_endpoints', proxy: null };
  }
  const timeoutMs = Math.max(1000, timeoutSec * 1000);
  const proxy = await readMacProxy();
  if (proxy && proxy.type === 'pac') {
    return { reachable: true, checkedAt: new Date().toISOString(), skipped: 'pac', proxy: 'PAC' };
  }
  const proxyLabel = proxy ? `${proxy.type}://${proxy.host}:${proxy.port}` : null;

  return new Promise((resolve) => {
    let pending = list.length;
    let settled = false;
    const errors = [];
    for (const ep of list) {
      probeEndpoint(ep, proxy, timeoutMs).then((res) => {
        if (settled) return;
        if (res.reachable) {
          settled = true;
          return resolve({
            reachable: true,
            checkedAt: new Date().toISOString(),
            endpoint: ep,
            proxy: proxyLabel,
          });
        }
        errors.push(`${ep}: ${res.error}`);
        pending -= 1;
        if (pending === 0) {
          settled = true;
          resolve({
            reachable: false,
            checkedAt: new Date().toISOString(),
            errorSummary: errors.join('; '),
            proxy: proxyLabel,
          });
        }
      });
    }
  });
}
