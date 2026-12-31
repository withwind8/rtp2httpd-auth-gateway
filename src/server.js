import http from 'node:http';
import https from 'node:https';
import fs from 'node:fs';
import { pathToFileURL } from 'node:url';
import { performance } from 'node:perf_hooks';
import { loadConfig, VERSION } from './config.js';
import {
  verifyCredentials,
  signSession,
  verifySession,
  parseCookies,
  buildSessionCookie,
  buildClearSessionCookie,
  parseBasicAuth,
  safeEqualStr,
} from './auth.js';
import { RateLimiter } from './ratelimit.js';
import {
  transformPlaylist,
  parsePlaylistInfo,
  stripQueryParam,
  stripQueryParamFromUrl,
  decodeSafe,
} from './playlist.js';

const HOP_BY_HOP = new Set([
  'connection',
  'keep-alive',
  'proxy-authenticate',
  'proxy-authorization',
  'te',
  'trailer',
  'transfer-encoding',
  'upgrade',
]);

const PLAYLIST_PATH = '/playlist.m3u';
const MAX_PLAYLIST_BYTES = 4 * 1024 * 1024;
const HOST_RE = /^[A-Za-z0-9](?:[A-Za-z0-9.\-:[\]]*[A-Za-z0-9\]])?$/;

function esc(value) {
  return String(value).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ));
}

function firstHeader(value) {
  if (Array.isArray(value)) return String(value[0] || '');
  return typeof value === 'string' ? value : '';
}

function normalizeIp(ip) {
  let out = String(ip || '').trim();
  if (out.startsWith('::ffff:')) out = out.slice(7);
  return out;
}

function isValidHost(host) {
  return typeof host === 'string' && host.length > 0 && host.length <= 255 && HOST_RE.test(host);
}

function pathnameOf(rawUrl) {
  try {
    return new URL(rawUrl, 'http://gateway.internal').pathname;
  } catch {
    return '/';
  }
}

function queryParamOf(rawUrl, name) {
  const q = rawUrl.indexOf('?');
  if (q < 0) return null;
  for (const segment of rawUrl.slice(q + 1).split('#')[0].split('&')) {
    if (!segment) continue;
    const eq = segment.indexOf('=');
    const rawKey = eq < 0 ? segment : segment.slice(0, eq);
    if (decodeSafe(rawKey.replace(/\+/g, ' ')) !== name) continue;
    const rawValue = eq < 0 ? '' : segment.slice(eq + 1);
    return decodeSafe(rawValue.replace(/\+/g, ' '));
  }
  return null;
}

/** Only allow same-origin absolute paths as redirect targets after login. */
function safeNext(next, fallback = '/player') {
  if (typeof next !== 'string' || next.length === 0 || next.length > 2048) return fallback;
  if (!next.startsWith('/') || next.startsWith('//') || next.startsWith('/\\')) return fallback;
  if (/[\r\n\\]/.test(next)) return fallback;
  if (next === '/login' || next.startsWith('/login?') || next === '/logout') return fallback;
  return next;
}

function encodeCookieValue(value) {
  return encodeURIComponent(value).replace(/%20/g, '%20');
}

function joinPath(base, path) {
  if (!base) return path.startsWith('/') ? path : `/${path}`;
  const left = base.replace(/\/+$/, '');
  const right = path.startsWith('/') ? path : `/${path}`;
  return left + right;
}

function readBody(req, limit) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let size = 0;
    let settled = false;
    req.on('data', (chunk) => {
      if (settled) return;
      size += chunk.length;
      if (size > limit) {
        settled = true;
        reject(new Error('body too large'));
        req.resume();
        return;
      }
      chunks.push(chunk);
    });
    req.on('end', () => {
      if (settled) return;
      settled = true;
      resolve(Buffer.concat(chunks).toString('utf8'));
    });
    req.on('error', (err) => {
      if (settled) return;
      settled = true;
      reject(err);
    });
  });
}

function loginPage({ username, next, error = '', locked = false, retryAfter = 0 }) {
  const message = error
    ? `<p class="msg" role="alert">${esc(error)}${locked && retryAfter > 0 ? `（约 ${retryAfter} 秒后可重试）` : ''}</p>`
    : '<p class="sub">请输入访问凭据，验证后可观看直播与使用播放器。</p>';
  return `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<meta name="robots" content="noindex, nofollow">
<title>IPTV 登录</title>
<style>
:root { color-scheme: dark light; --bg:#0f1216; --card:#171c23; --text:#e8edf4; --sub:#9aa7b8; --line:#2a323d; --accent:#3b82f6; --err:#ff6b6b; --input:#0d1117; }
@media (prefers-color-scheme: light) { :root { --bg:#f2f5f9; --card:#ffffff; --text:#1a2230; --sub:#5c6b80; --line:#d7dee9; --accent:#2563eb; --err:#c0392b; --input:#f7f9fc; } }
* { box-sizing: border-box; }
body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center; padding:24px; background:var(--bg); color:var(--text); font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif; }
.card { width:100%; max-width:360px; background:var(--card); border:1px solid var(--line); border-radius:14px; padding:28px 24px 22px; box-shadow:0 12px 40px rgba(0,0,0,.18); }
h1 { margin:0 0 6px; font-size:20px; font-weight:650; letter-spacing:.2px; }
.sub { margin:0 0 18px; color:var(--sub); font-size:13px; line-height:1.6; }
.msg { margin:0 0 14px; padding:9px 11px; border-radius:8px; font-size:13px; line-height:1.5; color:var(--err); background:color-mix(in srgb, var(--err) 12%, transparent); border:1px solid color-mix(in srgb, var(--err) 35%, transparent); }
label { display:block; margin:12px 0 6px; font-size:13px; color:var(--sub); }
input { width:100%; height:40px; padding:0 12px; border-radius:9px; border:1px solid var(--line); background:var(--input); color:var(--text); font-size:15px; outline:none; }
input:focus { border-color:var(--accent); box-shadow:0 0 0 3px color-mix(in srgb, var(--accent) 25%, transparent); }
button { width:100%; height:42px; margin-top:20px; border:0; border-radius:9px; background:var(--accent); color:#fff; font-size:15px; font-weight:600; cursor:pointer; }
button:hover { filter:brightness(1.08); }
button:disabled { opacity:.6; cursor:not-allowed; }
.foot { margin-top:14px; color:var(--sub); font-size:12px; text-align:center; opacity:.8; }
</style>
</head>
<body>
<main class="card">
<h1>IPTV 直播入口</h1>
${message}
<form method="post" action="/login" autocomplete="on">
<input type="hidden" name="next" value="${esc(next)}">
<label for="username">用户名</label>
<input id="username" name="username" type="text" value="${esc(username)}" autocomplete="username" autocapitalize="none" spellcheck="false" required${username ? '' : ' autofocus'}>
<label for="password">密码</label>
<input id="password" name="password" type="password" autocomplete="current-password" required${username ? ' autofocus' : ''}>
<button type="submit"${locked ? ' disabled' : ''}>登录</button>
</form>
<p class="foot">rtp2httpd-auth-gateway v${esc(VERSION)}</p>
</main>
</body>
</html>
`;
}

export function createGateway(config, overrides = {}) {
  const log = overrides.log ?? ((entry) => process.stdout.write(`${JSON.stringify(entry)}\n`));
  const now = overrides.now ?? (() => Date.now());
  const limiter = new RateLimiter(config.login);

  const upstream = new URL(config.upstreamUrl);
  const upstreamOrigin = upstream.origin;
  const upstreamHost = upstream.host;
  const upstreamHostname = upstream.hostname.replace(/^\[|\]$/g, '');
  const upstreamBasePath = upstream.pathname === '/' ? '' : upstream.pathname.replace(/\/+$/, '');
  const upstreamIsHttps = upstream.protocol === 'https:';

  const httpAgent = new http.Agent({ keepAlive: true, maxSockets: 512, maxFreeSockets: 64 });
  const httpsAgent = new https.Agent({ keepAlive: true, maxSockets: 64, maxFreeSockets: 16 });

  const upstreamHosts = new Set([
    upstreamHost.toLowerCase(),
    upstreamHostname.toLowerCase(),
    `localhost:${upstream.port || (upstreamIsHttps ? 443 : 80)}`,
    `127.0.0.1:${upstream.port || (upstreamIsHttps ? 443 : 80)}`,
  ]);

  let playlistCache = null; // { at: number, paths: Set<string> }
  let playlistInflight = null;

  function logAccess(ctx) {
    if (ctx.logged) return;
    ctx.logged = true;
    const { req, res } = ctx;
    log({
      time: new Date(now()).toISOString(),
      event: 'access',
      ip: clientIp(req),
      method: req.method,
      path: String(req.url || '').split('?')[0],
      status: res.statusCode,
      bytes: ctx.bytes,
      ms: Math.round(performance.now() - ctx.startedPerf),
      auth: ctx.auth,
      scope: ctx.scope,
    });
  }

  function clientIp(req) {
    if (config.trustProxy) {
      const xff = firstHeader(req.headers['x-forwarded-for']);
      const parts = xff.split(',').map((s) => s.trim()).filter(Boolean);
      if (parts.length > 0) {
        const last = normalizeIp(parts[parts.length - 1]);
        if (last) return last;
      }
    }
    return normalizeIp(req.socket?.remoteAddress || '');
  }

  function effectiveProto(req) {
    if (req.socket?.encrypted) return 'https';
    if (config.trustProxy) {
      const xfp = firstHeader(req.headers['x-forwarded-proto']).split(',')[0].trim().toLowerCase();
      if (xfp === 'https' || xfp === 'http') return xfp;
    }
    return 'http';
  }

  function publicHostOf(req) {
    let host = '';
    if (config.trustProxy) host = firstHeader(req.headers['x-forwarded-host']).split(',')[0].trim();
    if (!host) host = String(req.headers.host || '').trim();
    if (isValidHost(host)) return host;
    if (config.publicBaseUrl) return new URL(config.publicBaseUrl).host;
    return upstreamHost;
  }

  function publicOriginOf(req) {
    if (config.publicBaseUrl) return config.publicBaseUrl;
    return `${effectiveProto(req)}://${publicHostOf(req)}`;
  }

  function cookieSecure(req) {
    if (config.cookieSecure === 'always') return true;
    if (config.cookieSecure === 'never') return false;
    return effectiveProto(req) === 'https';
  }

  function baseHeaders(extra = {}) {
    return {
      'cache-control': 'no-store',
      'x-content-type-options': 'nosniff',
      'referrer-policy': 'no-referrer',
      ...extra,
    };
  }

  function sendText(res, status, text, extra = {}) {
    const buf = Buffer.from(text, 'utf8');
    res.writeHead(status, baseHeaders({
      'content-type': 'text/plain; charset=utf-8',
      'content-length': buf.length,
      ...extra,
    }));
    res.end(buf);
  }

  function sendHtml(res, status, html, extra = {}) {
    const buf = Buffer.from(html, 'utf8');
    res.writeHead(status, baseHeaders({
      'content-type': 'text/html; charset=utf-8',
      'content-length': buf.length,
      'content-security-policy': "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
      'x-frame-options': 'DENY',
      ...extra,
    }));
    res.end(buf);
  }

  function redirect(res, status, location, extra = {}) {
    res.writeHead(status, baseHeaders({ location, 'content-length': 0, ...extra }));
    res.end();
  }

  function upstreamRequestOptions(method, path, headers) {
    return {
      protocol: upstream.protocol,
      hostname: upstreamHostname,
      port: upstream.port || undefined,
      method,
      path,
      headers,
      agent: upstreamIsHttps ? httpsAgent : httpAgent,
    };
  }

  function upstreamRequestLib() {
    return upstreamIsHttps ? https : http;
  }

  function fetchUpstreamPlaylist() {
    return new Promise((resolve, reject) => {
      const headers = {
        host: upstreamHost,
        accept: '*/*',
        'accept-encoding': 'identity',
        'user-agent': `rtp2httpd-auth-gateway/${VERSION}`,
      };
      if (config.upstreamToken) headers.cookie = `r2h-token=${encodeCookieValue(config.upstreamToken)}`;
      let settled = false;
      const fail = (err) => {
        if (settled) return;
        settled = true;
        reject(err);
      };
      const req = upstreamRequestLib().request(
        upstreamRequestOptions('GET', joinPath(upstreamBasePath, PLAYLIST_PATH), headers),
        (res) => {
          const chunks = [];
          let size = 0;
          res.on('data', (chunk) => {
            size += chunk.length;
            if (size > MAX_PLAYLIST_BYTES) {
              req.destroy(new Error('upstream playlist too large'));
              return;
            }
            chunks.push(chunk);
          });
          res.on('end', () => {
            if (settled) return;
            settled = true;
            resolve({
              status: res.statusCode || 502,
              headers: res.headers,
              body: Buffer.concat(chunks).toString('utf8'),
            });
          });
          res.on('error', fail);
        },
      );
      req.setTimeout(config.upstreamTimeoutMs, () => req.destroy(new Error('upstream playlist timeout')));
      req.on('error', fail);
      req.end();
    });
  }

  async function getAllowedPaths() {
    const t = now();
    if (playlistCache && t - playlistCache.at < config.playlistCacheMs) {
      return { paths: playlistCache.paths, available: true };
    }
    if (playlistInflight) return playlistInflight;
    playlistInflight = (async () => {
      try {
        const res = await fetchUpstreamPlaylist();
        if (res.status !== 200) throw new Error(`upstream playlist returned ${res.status}`);
        const paths = parsePlaylistInfo(res.body).paths;
        playlistCache = { at: now(), paths };
        return { paths, available: true };
      } catch {
        if (playlistCache) return { paths: playlistCache.paths, available: true };
        return { paths: null, available: false };
      } finally {
        playlistInflight = null;
      }
    })();
    return playlistInflight;
  }

  async function handlePlaylist(req, res, ctx) {
    let upstreamRes;
    try {
      upstreamRes = await fetchUpstreamPlaylist();
    } catch {
      sendText(res, 502, 'Bad Gateway: upstream playlist unavailable\n');
      return;
    }
    if (upstreamRes.status !== 200) {
      sendText(res, 502, `Bad Gateway: upstream playlist returned ${upstreamRes.status}\n`);
      return;
    }
    const publicOrigin = publicOriginOf(req);
    const publicHost = (() => {
      try {
        return new URL(publicOrigin).host.toLowerCase();
      } catch {
        return '';
      }
    })();
    const body = transformPlaylist(upstreamRes.body, {
      publicOrigin,
      upstreamOrigin,
      upstreamHosts,
      publicHost,
      token: config.playbackToken,
      tokenParam: config.tokenParam,
    });
    playlistCache = { at: now(), paths: parsePlaylistInfo(upstreamRes.body).paths };
    const buf = Buffer.from(body, 'utf8');
    res.writeHead(200, baseHeaders({
      'content-type': 'audio/x-mpegurl; charset=utf-8',
      'content-length': buf.length,
    }));
    if (req.method === 'HEAD') res.end();
    else res.end(buf);
  }

  function rewriteLocation(location, req) {
    if (typeof location !== 'string' || location === '') return location;
    let out = location;
    if (out === upstreamOrigin) out = `${publicOriginOf(req)}/`;
    else if (out.startsWith(`${upstreamOrigin}/`) || out.startsWith(`${upstreamOrigin}?`) || out.startsWith(`${upstreamOrigin}#`)) {
      out = publicOriginOf(req) + out.slice(upstreamOrigin.length);
    }
    return stripQueryParamFromUrl(out, 'r2h-token');
  }

  function proxyRequest(req, res, ctx) {
    const qIdx = req.url.indexOf('?');
    const rawPath = qIdx >= 0 ? req.url.slice(0, qIdx) : req.url;
    const rawQuery = qIdx >= 0 ? req.url.slice(qIdx + 1) : '';
    const cleanQuery = stripQueryParam(rawQuery, config.tokenParam);
    const targetPath = joinPath(upstreamBasePath, rawPath) + (cleanQuery ? `?${cleanQuery}` : '');

    const headers = {};
    for (const [name, value] of Object.entries(req.headers)) {
      const lower = name.toLowerCase();
      if (value === undefined) continue;
      if (HOP_BY_HOP.has(lower)) continue;
      if (lower === 'authorization' || lower === 'cookie' || lower === 'host') continue;
      if (lower === 'x-forwarded-for' || lower === 'x-real-ip' || lower === 'x-forwarded-host' || lower === 'x-forwarded-proto') continue;
      if (lower === 'accept-encoding') continue;
      headers[lower] = value;
    }
    const ip = clientIp(req);
    headers.host = upstreamHost;
    headers['accept-encoding'] = 'identity';
    headers['x-forwarded-for'] = ip;
    headers['x-real-ip'] = ip;
    headers['x-forwarded-host'] = publicHostOf(req);
    headers['x-forwarded-proto'] = effectiveProto(req);
    if (config.upstreamToken) headers.cookie = `r2h-token=${encodeCookieValue(config.upstreamToken)}`;

    const upReq = upstreamRequestLib().request(
      upstreamRequestOptions(req.method, targetPath, headers),
      (upRes) => {
        const status = upRes.statusCode || 502;
        const responseHeaders = {};
        for (const [name, value] of Object.entries(upRes.headers)) {
          const lower = name.toLowerCase();
          if (value === undefined) continue;
          if (HOP_BY_HOP.has(lower) || lower === 'set-cookie') continue;
          responseHeaders[lower] = value;
        }
        if (responseHeaders.location) responseHeaders.location = rewriteLocation(responseHeaders.location, req);
        res.writeHead(status, responseHeaders);
        res.flushHeaders();
        upRes.pipe(res);
        upRes.on('error', () => res.destroy());
      },
    );

    upReq.on('error', () => {
      if (!res.headersSent) {
        sendText(res, 502, 'Bad Gateway: upstream unavailable\n');
      } else if (!res.writableEnded) {
        res.destroy();
      }
    });

    res.on('close', () => {
      if (!res.writableFinished) upReq.destroy();
    });
    req.on('error', () => upReq.destroy());

    if (req.method === 'GET' || req.method === 'HEAD' || req.method === 'OPTIONS' || req.method === 'DELETE') {
      upReq.end();
    } else {
      req.pipe(upReq);
    }
  }

  function authenticate(req) {
    const cookies = parseCookies(req.headers.cookie);
    const sessionValue = cookies[config.cookieName];
    if (sessionValue && verifySession(config, sessionValue, now())) {
      return { level: 'full', method: 'session' };
    }

    const authz = req.headers.authorization;
    if (typeof authz === 'string' && /^Basic\s+/i.test(authz)) {
      const ip = clientIp(req);
      const wait = limiter.retryAfter(ip, now());
      if (wait > 0) return { level: 'locked', retryAfter: wait };
      const parsed = parseBasicAuth(authz);
      if (parsed && verifyCredentials(parsed.user, parsed.pass, config)) {
        limiter.reset(ip);
        return { level: 'full', method: 'basic' };
      }
      limiter.recordFailure(ip, now());
      return { level: 'none', bad: true };
    }

    const tokenValue = queryParamOf(req.url, config.tokenParam);
    if (tokenValue !== null) {
      if (safeEqualStr(tokenValue, config.playbackToken)) return { level: 'token', method: 'token' };
      return { level: 'none', bad: true };
    }

    return { level: 'none' };
  }

  function respondUnauthenticated(req, res, ctx, { bad }) {
    const accept = firstHeader(req.headers.accept).toLowerCase();
    const wantsHtml = accept.includes('text/html');
    const hasAuthHeader = typeof req.headers.authorization === 'string';
    if (!bad && !hasAuthHeader && wantsHtml && (req.method === 'GET' || req.method === 'HEAD')) {
      const next = req.url === '/' ? '/player' : safeNext(req.url, '/player');
      redirect(res, 302, `/login?next=${encodeURIComponent(next)}`);
      return;
    }
    sendText(res, 401, 'Unauthorized\n', {
      'www-authenticate': `Basic realm="${config.realm || 'rtp2httpd'}", charset="UTF-8"`,
    });
  }

  async function handleLoginGet(req, res) {
    const url = new URL(req.url, 'http://gateway.internal');
    const next = safeNext(url.searchParams.get('next'), '/player');
    const cookies = parseCookies(req.headers.cookie);
    const sessionValue = cookies[config.cookieName];
    if (sessionValue && verifySession(config, sessionValue, now())) {
      redirect(res, 303, next);
      return;
    }
    sendHtml(res, 200, loginPage({ username: config.authUser, next }));
  }

  async function handleLoginPost(req, res, ctx) {
    const contentType = firstHeader(req.headers['content-type']).toLowerCase();
    if (!contentType.startsWith('application/x-www-form-urlencoded')) {
      sendText(res, 415, 'Unsupported Media Type\n');
      return;
    }
    const ip = clientIp(req);
    const locked = limiter.retryAfter(ip, now());
    if (locked > 0) {
      ctx.auth = 'locked';
      sendHtml(res, 429, loginPage({
        username: config.authUser, next: '/player', error: '尝试次数过多，请稍后再试', locked: true, retryAfter: locked,
      }), { 'retry-after': String(locked) });
      return;
    }

    let body;
    try {
      body = await readBody(req, 16 * 1024);
    } catch {
      sendText(res, 413, 'Payload Too Large\n');
      return;
    }
    const form = new URLSearchParams(body);
    const username = form.get('username') ?? '';
    const password = form.get('password') ?? '';
    const next = safeNext(form.get('next'), '/player');

    if (verifyCredentials(username, password, config)) {
      limiter.reset(ip);
      ctx.auth = 'password';
      ctx.scope = 'full';
      const token = signSession(config, now());
      redirect(res, 303, next, {
        'set-cookie': buildSessionCookie(config, token, { secure: cookieSecure(req), maxAgeSeconds: config.sessionTtlSeconds }),
      });
      return;
    }

    limiter.recordFailure(ip, now());
    const wait = limiter.retryAfter(ip, now());
    ctx.auth = 'failed';
    if (wait > 0) {
      sendHtml(res, 429, loginPage({
        username: config.authUser, next, error: '尝试次数过多，请稍后再试', locked: true, retryAfter: wait,
      }), { 'retry-after': String(wait) });
    } else {
      sendHtml(res, 401, loginPage({
        username: config.authUser, next, error: '用户名或密码错误',
      }));
    }
  }

  async function handler(req, res) {
    const startedPerf = performance.now();
    const ctx = { req, res, startedPerf, auth: 'none', scope: null, bytes: 0, logged: false };
    const origWrite = res.write.bind(res);
    const origEnd = res.end.bind(res);
    res.write = (chunk, ...args) => {
      if (chunk && typeof chunk !== 'function') {
        ctx.bytes += typeof chunk === 'string' ? Buffer.byteLength(chunk) : chunk.length;
      }
      return origWrite(chunk, ...args);
    };
    res.end = (chunk, ...args) => {
      if (chunk && typeof chunk === 'function') {
        ctx.bytes += 0;
        return origEnd(chunk, ...args);
      }
      if (chunk) ctx.bytes += typeof chunk === 'string' ? Buffer.byteLength(chunk) : chunk.length;
      return origEnd(chunk, ...args);
    };
    res.on('close', () => logAccess(ctx));

    try {
      const pathname = pathnameOf(req.url);

      if (pathname === '/login') {
        if (req.method === 'GET' || req.method === 'HEAD') {
          await handleLoginGet(req, res);
          return;
        }
        if (req.method === 'POST') {
          await handleLoginPost(req, res, ctx);
          return;
        }
        sendText(res, 405, 'Method Not Allowed\n', { allow: 'GET, POST' });
        return;
      }

      if (pathname === '/logout') {
        if (req.method !== 'POST') {
          sendText(res, 405, 'Method Not Allowed\n', { allow: 'POST' });
          return;
        }
        ctx.auth = 'logout';
        redirect(res, 303, '/login', {
          'set-cookie': buildClearSessionCookie(config, { secure: cookieSecure(req) }),
        });
        return;
      }

      const auth = authenticate(req);
      if (auth.level === 'locked') {
        ctx.auth = 'locked';
        sendText(res, 429, 'Too Many Requests\n', { 'retry-after': String(auth.retryAfter) });
        return;
      }
      if (auth.level === 'none') {
        ctx.auth = auth.bad ? 'failed' : 'none';
        respondUnauthenticated(req, res, ctx, { bad: Boolean(auth.bad) });
        return;
      }

      ctx.auth = auth.method;
      ctx.scope = auth.level === 'full' ? 'full' : 'playback';

      if (auth.level === 'full') {
        if (pathname === '/' && (req.method === 'GET' || req.method === 'HEAD')) {
          redirect(res, 302, '/player');
          return;
        }
        if (pathname === PLAYLIST_PATH) {
          await handlePlaylist(req, res, ctx);
          return;
        }
        proxyRequest(req, res, ctx);
        return;
      }

      // Playback-token scope: read-only, playlist + EPG + channels listed in the playlist.
      if (req.method !== 'GET' && req.method !== 'HEAD') {
        sendText(res, 403, 'Forbidden: playback token is read-only\n');
        return;
      }
      if (pathname === PLAYLIST_PATH) {
        await handlePlaylist(req, res, ctx);
        return;
      }
      const allowed = await getAllowedPaths();
      if (!allowed.available) {
        sendText(res, 503, 'Service Unavailable: playlist cache unavailable\n');
        return;
      }
      if (!allowed.paths.has(pathname) && !allowed.paths.has(decodeSafe(pathname))) {
        sendText(res, 403, 'Forbidden: path not in playlist\n');
        return;
      }
      proxyRequest(req, res, ctx);
    } catch {
      if (!res.headersSent) {
        try {
          sendText(res, 500, 'Internal Server Error\n');
        } catch {
          res.destroy();
        }
      } else if (!res.writableEnded) {
        res.destroy();
      }
    }
  }

  function close() {
    httpAgent.destroy();
    httpsAgent.destroy();
  }

  return { handler, close };
}

async function runHealthcheck(config) {
  let host = config.listenHost;
  if (!host || host === '0.0.0.0' || host === '::') host = '127.0.0.1';
  if (host.includes(':') && !host.startsWith('[')) host = `[${host}]`;
  const secure = Boolean(config.tlsCertFile && config.tlsKeyFile);
  const lib = secure ? https : http;
  return new Promise((resolve) => {
    const req = lib.request({
      host,
      port: config.port,
      path: '/login',
      method: 'GET',
      timeout: 4000,
      rejectUnauthorized: false,
    }, (res) => {
      res.resume();
      resolve(res.statusCode === 200);
    });
    req.on('timeout', () => { req.destroy(); resolve(false); });
    req.on('error', () => resolve(false));
    req.end();
  });
}

export async function startServer(config = loadConfig()) {
  const gateway = createGateway(config);
  let server;
  if (config.tlsCertFile && config.tlsKeyFile) {
    server = https.createServer({
      cert: fs.readFileSync(config.tlsCertFile),
      key: fs.readFileSync(config.tlsKeyFile),
      minVersion: 'TLSv1.2',
    }, gateway.handler);
  } else {
    server = http.createServer(gateway.handler);
  }
  server.headersTimeout = 30000;
  server.requestTimeout = 60000;
  server.keepAliveTimeout = 65000;
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(config.port, config.listenHost, () => {
      server.off('error', reject);
      resolve();
    });
  });

  const entry = {
    time: new Date().toISOString(),
    event: 'start',
    version: VERSION,
    listen: `${config.listenHost}:${config.port}`,
    tls: Boolean(config.tlsCertFile),
    upstream: config.upstreamUrl,
    upstreamToken: Boolean(config.upstreamToken),
    publicBaseUrl: config.publicBaseUrl || null,
    tokenParam: config.tokenParam,
  };
  process.stdout.write(`${JSON.stringify(entry)}\n`);

  let stopping = false;
  const shutdown = () => {
    if (stopping) return;
    stopping = true;
    server.close(() => {
      gateway.close();
      process.exit(0);
    });
    setTimeout(() => {
      gateway.close();
      process.exit(0);
    }, 8000).unref();
  };
  process.on('SIGTERM', shutdown);
  process.on('SIGINT', shutdown);
  return { server, gateway };
}

async function main() {
  const health = process.argv.includes('--healthcheck');
  let config;
  try {
    config = loadConfig();
  } catch (err) {
    process.stderr.write(`configuration error: ${err.message}\n`);
    process.exit(health ? 1 : 2);
  }
  if (health) {
    const ok = await runHealthcheck(config);
    process.exit(ok ? 0 : 1);
  }
  try {
    await startServer(config);
  } catch (err) {
    process.stderr.write(`startup error: ${err && err.message ? err.message : err}\n`);
    process.exit(1);
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  await main();
}
