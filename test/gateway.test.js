import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { once } from 'node:events';
import { createGateway } from '../src/server.js';
import { loadConfig } from '../src/config.js';
import {
  transformPlaylist,
  parsePlaylistInfo,
  stripQueryParam,
  stripQueryParamFromUrl,
  addTokenParam,
} from '../src/playlist.js';

const USER = 'tester';
const PASS = 'correct-horse-battery';
const BASIC_OK = `Basic ${Buffer.from(`${USER}:${PASS}`).toString('base64')}`;
const basic = (user = USER, pass = PASS) => `Basic ${Buffer.from(`${user}:${pass}`).toString('base64')}`;

function playlistBody(origin, version = 1) {
  const lines = [
    `#EXTM3U x-tvg-url="${origin}/epg.xml.gz"`,
    '',
    '#EXTINF:-1 tvg-id="1" tvg-logo="https://cdn.example.com/logo.png" group-title="4K超高清",CCTV-4K',
    `${origin}/4K%E8%B6%85%E9%AB%98%E6%B8%85/CCTV-4K%20%E8%B6%85%E9%AB%98%E6%B8%85%2850fps%29`,
    '#EXTINF:-1 group-title="CCTV",CCTV-1',
    `${origin}/CCTV/CCTV-1?fcc=124.75.25.211%3A7777`,
  ];
  if (version > 1) {
    lines.push('#EXTINF:-1 group-title="CCTV",CCTV-2', `${origin}/CCTV/CCTV-2`);
  }
  lines.push('');
  return lines.join('\n');
}

async function createUpstream() {
  const requests = [];
  let version = 1;
  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const url = new URL(req.url, 'http://internal');
    requests.push({
      method: req.method,
      url: req.url,
      path: url.pathname,
      query: url.search,
      headers: req.headers,
      body: Buffer.concat(chunks).toString('utf8'),
    });
    const origin = `http://127.0.0.1:${server.address().port}`;
    const p = url.pathname;
    if (p === '/playlist.m3u') {
      res.writeHead(200, { 'content-type': 'audio/x-mpegurl' });
      res.end(playlistBody(origin, version));
      return;
    }
    if (p === '/epg.xml.gz') {
      res.writeHead(200, { 'content-type': 'application/gzip' });
      res.end('EPGDATA');
      return;
    }
    if (p === '/status') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end('<h1>status-page</h1>');
      return;
    }
    if (p === '/status/api/reload-config') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end('{"ok":true}');
      return;
    }
    if (p === '/player') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end('<h1>player-page</h1>');
      return;
    }
    if (p === '/redirect') {
      res.writeHead(302, { location: `${origin}/status` });
      res.end();
      return;
    }
    if (p === '/setcookie') {
      res.writeHead(200, { 'set-cookie': 'r2h-token=leak; Path=/; HttpOnly', 'content-type': 'text/plain' });
      res.end('ok');
      return;
    }
    if (p === '/slow') {
      res.writeHead(200, { 'content-type': 'video/mp2t' });
      res.write('CHUNK1');
      setTimeout(() => {
        res.write('CHUNK2');
        res.end();
      }, 150);
      return;
    }
    if (p === '/echo') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ url: req.url, headers: req.headers }));
      return;
    }
    if (p === '/4K%E8%B6%85%E9%AB%98%E6%B8%85/CCTV-4K%20%E8%B6%85%E9%AB%98%E6%B8%85%2850fps%29'
      || p === '/CCTV/CCTV-1' || p === '/CCTV/CCTV-2') {
      res.writeHead(200, { 'content-type': 'video/mp2t' });
      res.end(`TS-DATA:${req.url}`);
      return;
    }
    res.writeHead(404, { 'content-type': 'text/plain' });
    res.end('nope');
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const origin = `http://127.0.0.1:${server.address().port}`;
  return {
    server,
    origin,
    requests,
    setVersion(v) { version = v; },
    lastRequest() { return requests[requests.length - 1]; },
    clear() { requests.length = 0; },
    async close() {
      server.closeAllConnections?.();
      await new Promise((resolve) => server.close(resolve));
    },
  };
}

function baseEnv(upstreamOrigin, extra = {}) {
  return {
    AUTH_USER: USER,
    AUTH_PASSWORD: PASS,
    UPSTREAM_URL: upstreamOrigin,
    TRUST_PROXY: 'true',
    PLAYLIST_CACHE_SECONDS: '60',
    LOGIN_MAX_ATTEMPTS: '5',
    LOGIN_WINDOW_SECONDS: '60',
    LOGIN_LOCKOUT_SECONDS: '60',
    ...extra,
  };
}

async function startGateway(upstreamOrigin, env = {}, overrides = {}) {
  const config = loadConfig(baseEnv(upstreamOrigin, env));
  const logs = [];
  const gateway = createGateway(config, { log: (entry) => logs.push(entry), ...overrides });
  const server = http.createServer(gateway.handler);
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const baseUrl = `http://127.0.0.1:${server.address().port}`;
  return {
    config,
    gateway,
    server,
    baseUrl,
    logs,
    close: async () => {
      server.closeAllConnections?.();
      await new Promise((resolve) => server.close(resolve));
      gateway.close();
    },
  };
}

function cookieFrom(res, name) {
  const setCookies = typeof res.headers.getSetCookie === 'function' ? res.headers.getSetCookie() : [];
  for (const c of setCookies) {
    const first = c.split(';')[0];
    if (first.startsWith(`${name}=`)) return { pair: first, raw: c };
  }
  return null;
}

async function login(gw, next = '/status') {
  const res = await fetch(`${gw.baseUrl}/login`, {
    method: 'POST',
    redirect: 'manual',
    headers: { 'content-type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams({ username: USER, password: PASS, next }),
  });
  assert.equal(res.status, 303);
  const cookie = cookieFrom(res, gw.config.cookieName);
  assert.ok(cookie, 'session cookie must be set');
  return { res, cookie };
}

async function setup(env = {}, overrides = {}) {
  const upstream = await createUpstream();
  const gw = await startGateway(upstream.origin, env, overrides);
  return {
    upstream,
    gw,
    close: async () => {
      await gw.close();
      await upstream.close();
    },
  };
}

/* ------------------------------------------------------------------ */
/* playlist helpers                                                    */
/* ------------------------------------------------------------------ */

test('playlist helpers preserve unrelated query parameters verbatim', () => {
  assert.equal(stripQueryParam('a=1&gw_token=secret&b=%E4%B8%AD', 'gw_token'), 'a=1&b=%E4%B8%AD');
  assert.equal(stripQueryParam('gw_token=x', 'gw_token'), '');
  assert.equal(stripQueryParamFromUrl('https://h/p?r2h-token=x&a=1#frag', 'r2h-token'), 'https://h/p?a=1#frag');
  assert.equal(addTokenParam('https://h/p?fcc=1%3A2', 'tok', 'gw_token'), 'https://h/p?fcc=1%3A2&gw_token=tok');
  assert.equal(addTokenParam('https://h/p?gw_token=old&x=1', 'tok', 'gw_token'), 'https://h/p?x=1&gw_token=tok');
});

test('transformPlaylist rewrites playlist URLs and internal attributes only', () => {
  const raw = [
    '#EXTM3U x-tvg-url="http://192.168.1.100:5140/epg.xml.gz"',
    '#EXTINF:-1 tvg-logo="https://cdn.example.com/a.png" catchup-source="http://192.168.1.100:5140/rtsp/1.2.3.4:554/ch?playseek={utc}"',
    'http://192.168.1.100:5140/CCTV/CCTV-1?fcc=1.2.3.4%3A7777',
    'Group/Relative%20Channel',
    '/Root/Channel',
    'rtsp://1.2.3.4:554/live',
  ].join('\n');
  const out = transformPlaylist(raw, {
    publicOrigin: 'https://iptv.example.com',
    upstreamOrigin: 'http://192.168.1.100:5140',
    upstreamHosts: new Set(['192.168.1.100:5140', '192.168.1.100']),
    publicHost: 'iptv.example.com',
    token: 'TOK',
    tokenParam: 'gw_token',
  });
  const lines = out.split('\n');
  assert.match(lines[0], /x-tvg-url="https:\/\/iptv\.example\.com\/epg\.xml\.gz\?gw_token=TOK"/);
  assert.match(lines[1], /tvg-logo="https:\/\/cdn\.example\.com\/a\.png"/);
  assert.match(lines[1], /catchup-source="https:\/\/iptv\.example\.com\/rtsp\/1\.2\.3\.4:554\/ch\?playseek=\{utc\}&gw_token=TOK"/);
  assert.equal(lines[2], 'https://iptv.example.com/CCTV/CCTV-1?fcc=1.2.3.4%3A7777&gw_token=TOK');
  assert.equal(lines[3], 'https://iptv.example.com/Group/Relative%20Channel?gw_token=TOK');
  assert.equal(lines[4], 'https://iptv.example.com/Root/Channel?gw_token=TOK');
  assert.equal(lines[5], 'rtsp://1.2.3.4:554/live');
});

test('parsePlaylistInfo extracts channel and EPG paths', () => {
  const { paths } = parsePlaylistInfo(playlistBody('http://192.168.1.100:5140', 1));
  assert.ok(paths.has('/CCTV/CCTV-1'));
  assert.ok(paths.has('/CCTV/CCTV-2') === false);
  assert.ok(paths.has('/epg.xml.gz'));
  assert.ok(paths.has('/4K%E8%B6%85%E9%AB%98%E6%B8%85/CCTV-4K%20%E8%B6%85%E9%AB%98%E6%B8%85%2850fps%29'));
});

/* ------------------------------------------------------------------ */
/* authentication behaviour                                            */
/* ------------------------------------------------------------------ */

test('unauthenticated requests: browser redirects to login, APIs get 401 Basic', async () => {
  const ctx = await setup();
  try {
    const browser = await fetch(`${ctx.gw.baseUrl}/status`, {
      redirect: 'manual', headers: { accept: 'text/html,application/xhtml+xml' },
    });
    assert.equal(browser.status, 302);
    assert.equal(browser.headers.get('location'), '/login?next=%2Fstatus');
    assert.equal(ctx.upstream.requests.length, 0, 'must not touch upstream before auth');

    const api = await fetch(`${ctx.gw.baseUrl}/status`, {
      redirect: 'manual', headers: { accept: 'application/json' },
    });
    assert.equal(api.status, 401);
    assert.match(api.headers.get('www-authenticate') || '', /^Basic realm="rtp2httpd"/);
    assert.equal(ctx.upstream.requests.length, 0);

    const root = await fetch(`${ctx.gw.baseUrl}/`, {
      redirect: 'manual', headers: { accept: 'text/html' },
    });
    assert.equal(root.status, 302);
    assert.equal(root.headers.get('location'), '/login?next=%2Fplayer');

    const badToken = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-1?gw_token=wrong`, { redirect: 'manual' });
    assert.equal(badToken.status, 401);
    assert.equal(ctx.upstream.requests.length, 0);
  } finally {
    await ctx.close();
  }
});

test('login page is served and login POST creates a hardened session cookie', async () => {
  const ctx = await setup();
  try {
    const page = await fetch(`${ctx.gw.baseUrl}/login`, { headers: { accept: 'text/html' } });
    assert.equal(page.status, 200);
    assert.match(await page.text(), /<form method="post" action="\/login"/);
    assert.match(page.headers.get('content-security-policy') || '', /default-src 'none'/);
    assert.equal(page.headers.get('cache-control'), 'no-store');
    assert.equal(page.headers.get('x-frame-options'), 'DENY');

    const res = await fetch(`${ctx.gw.baseUrl}/login`, {
      method: 'POST',
      redirect: 'manual',
      headers: { 'content-type': 'application/x-www-form-urlencoded', 'x-forwarded-proto': 'https' },
      body: new URLSearchParams({ username: USER, password: PASS, next: '/status' }),
    });
    assert.equal(res.status, 303);
    assert.equal(res.headers.get('location'), '/status');
    const setCookie = res.headers.getSetCookie().join('\n');
    assert.match(setCookie, /HttpOnly/);
    assert.match(setCookie, /SameSite=Lax/);
    assert.match(setCookie, /Secure/);
    assert.match(setCookie, /Max-Age=604800/);

    const cookiePair = cookieFrom(res, ctx.gw.config.cookieName).pair;
    const status = await fetch(`${ctx.gw.baseUrl}/status`, {
      headers: { cookie: cookiePair, 'x-forwarded-proto': 'https' },
    });
    assert.equal(status.status, 200);
    assert.match(await status.text(), /status-page/);

    // Session cookie works for POST APIs (status page actions) too.
    const action = await fetch(`${ctx.gw.baseUrl}/status/api/reload-config`, {
      method: 'POST', headers: { cookie: cookiePair },
    });
    assert.equal(action.status, 200);
    const last = ctx.upstream.lastRequest();
    assert.equal(last.method, 'POST');
    assert.equal(last.path, '/status/api/reload-config');

    // Logged-in visit to /login redirects onward.
    const again = await fetch(`${ctx.gw.baseUrl}/login?next=%2Fplayer`, {
      redirect: 'manual', headers: { cookie: cookiePair },
    });
    assert.equal(again.status, 303);
    assert.equal(again.headers.get('location'), '/player');

    // Logout clears the cookie.
    const logout = await fetch(`${ctx.gw.baseUrl}/logout`, {
      method: 'POST', redirect: 'manual', headers: { cookie: cookiePair },
    });
    assert.equal(logout.status, 303);
    assert.match(logout.headers.getSetCookie().join('\n'), /Max-Age=0/);
  } finally {
    await ctx.close();
  }
});

test('wrong password returns 401 and brute force is rate limited (login + Basic)', async () => {
  const ctx = await setup({ LOGIN_MAX_ATTEMPTS: '3', LOGIN_LOCKOUT_SECONDS: '60' });
  try {
    for (let i = 0; i < 3; i += 1) {
      const bad = await fetch(`${ctx.gw.baseUrl}/status`, { headers: { authorization: basic(USER, 'wrong-password') } });
      assert.equal(bad.status, 401);
    }
    const locked = await fetch(`${ctx.gw.baseUrl}/status`, { headers: { authorization: BASIC_OK } });
    assert.equal(locked.status, 429);
    assert.equal(locked.headers.get('retry-after'), '60');

    const lockedPost = await fetch(`${ctx.gw.baseUrl}/login`, {
      method: 'POST',
      redirect: 'manual',
      headers: { 'content-type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({ username: USER, password: PASS }),
    });
    assert.equal(lockedPost.status, 429);
    assert.match(lockedPost.headers.get('set-cookie') || '', /^$/);

    // A different client IP (right-most X-Forwarded-For entry) is unaffected.
    const otherIp = await fetch(`${ctx.gw.baseUrl}/status`, {
      headers: { authorization: BASIC_OK, 'x-forwarded-for': '198.51.100.7' },
    });
    assert.equal(otherIp.status, 200);
  } finally {
    await ctx.close();
  }
});

test('session expiry, tampering and open-redirect protection', async () => {
  let clock = Date.now();
  const ctx = await setup({ SESSION_TTL_SECONDS: '60' }, { now: () => clock });
  try {
    const { cookie } = await login(ctx.gw);
    const ok = await fetch(`${ctx.gw.baseUrl}/status`, { headers: { cookie: cookie.pair } });
    assert.equal(ok.status, 200);

    // Tampered signature is rejected.
    const tampered = `${cookie.pair.slice(0, -2)}xx`;
    const bad = await fetch(`${ctx.gw.baseUrl}/status`, {
      headers: { cookie: tampered, accept: 'application/json' },
    });
    assert.equal(bad.status, 401);

    // Expired session is rejected.
    clock += 61 * 1000;
    const expired = await fetch(`${ctx.gw.baseUrl}/status`, {
      headers: { cookie: cookie.pair, accept: 'application/json' },
    });
    assert.equal(expired.status, 401);

    // Non-local next targets fall back to /player.
    clock = Date.now();
    for (const next of ['https://evil.example/x', '//evil.example', '/\\evil.example', '/login']) {
      const res = await fetch(`${ctx.gw.baseUrl}/login`, {
        method: 'POST',
        redirect: 'manual',
        headers: { 'content-type': 'application/x-www-form-urlencoded' },
        body: new URLSearchParams({ username: USER, password: PASS, next }),
      });
      assert.equal(res.status, 303);
      assert.equal(res.headers.get('location'), '/player', `next=${next}`);
    }
  } finally {
    await ctx.close();
  }
});

test('Basic auth works and proxied requests are sanitised and keep rtp2httpd compatible', async () => {
  const ctx = await setup({ UPSTREAM_TOKEN: 'upstream-secret-123' });
  try {
    const res = await fetch(`${ctx.gw.baseUrl}/status`, {
      headers: {
        authorization: BASIC_OK,
        cookie: 'client_cookie=should-not-leak; r2h-token=client-supplied',
        'x-forwarded-for': '1.1.1.1, 203.0.113.50',
        'x-forwarded-host': 'iptv.example.com',
        'x-forwarded-proto': 'https',
        'x-real-ip': '1.1.1.1',
        'x-custom-test': 'yes',
      },
    });
    assert.equal(res.status, 200);
    assert.match(await res.text(), /status-page/);
    const up = ctx.upstream.lastRequest();
    assert.equal(up.headers.authorization, undefined);
    assert.equal(up.headers.cookie, 'r2h-token=upstream-secret-123');
    assert.equal(up.headers.host, new URL(ctx.upstream.origin).host);
    assert.equal(up.headers['x-forwarded-for'], '203.0.113.50');
    assert.equal(up.headers['x-real-ip'], '203.0.113.50');
    assert.equal(up.headers['x-forwarded-host'], 'iptv.example.com');
    assert.equal(up.headers['x-forwarded-proto'], 'https');
    assert.equal(up.headers['x-custom-test'], 'yes');
    assert.equal(up.headers['accept-encoding'], 'identity');

    // Root redirects to the built-in player once authenticated.
    const root = await fetch(`${ctx.gw.baseUrl}/`, { redirect: 'manual', headers: { authorization: BASIC_OK } });
    assert.equal(root.status, 302);
    assert.equal(root.headers.get('location'), '/player');

    // Upstream redirects pointing at the internal origin are rewritten to the public origin.
    const redir = await fetch(`${ctx.gw.baseUrl}/redirect`, {
      redirect: 'manual',
      headers: { authorization: BASIC_OK, 'x-forwarded-host': 'iptv.example.com', 'x-forwarded-proto': 'https' },
    });
    assert.equal(redir.status, 302);
    assert.equal(redir.headers.get('location'), 'https://iptv.example.com/status');

    // Upstream Set-Cookie (e.g. r2h-token) must never reach clients.
    const cookieRes = await fetch(`${ctx.gw.baseUrl}/setcookie`, { headers: { authorization: BASIC_OK } });
    assert.equal(cookieRes.status, 200);
    assert.equal(cookieRes.headers.getSetCookie().length, 0);

    // Upstream 404 passes through.
    const notFound = await fetch(`${ctx.gw.baseUrl}/missing`, { headers: { authorization: BASIC_OK } });
    assert.equal(notFound.status, 404);
    assert.equal(await notFound.text(), 'nope');

    // Our token query param is stripped before forwarding, other params stay verbatim.
    const echo = await fetch(`${ctx.gw.baseUrl}/echo?a=1&gw_token=whatever&b=%E4%B8%AD`, {
      headers: { authorization: BASIC_OK },
    });
    const echoBody = await echo.json();
    assert.equal(echoBody.url, '/echo?a=1&b=%E4%B8%AD');
  } finally {
    await ctx.close();
  }
});

/* ------------------------------------------------------------------ */
/* playback token scope and playlist rewriting                         */
/* ------------------------------------------------------------------ */

test('playlist is rewritten to the public HTTPS origin and URLs carry a playback token', async () => {
  const ctx = await setup({ UPSTREAM_TOKEN: 'upstream-secret-123' });
  try {
    const res = await fetch(`${ctx.gw.baseUrl}/playlist.m3u`, {
      headers: {
        authorization: BASIC_OK,
        'x-forwarded-host': 'iptv.example.com',
        'x-forwarded-proto': 'https',
      },
    });
    assert.equal(res.status, 200);
    assert.equal(res.headers.get('cache-control'), 'no-store');
    assert.match(res.headers.get('content-type') || '', /audio\/x-mpegurl/);
    const body = await res.text();

    assert.ok(!body.includes(ctx.upstream.origin), 'internal upstream origin must not leak into playlist');
    assert.match(body, /#EXTM3U x-tvg-url="https:\/\/iptv\.example\.com\/epg\.xml\.gz\?gw_token=[A-Za-z0-9_-]+"/);
    assert.match(body, /tvg-logo="https:\/\/cdn\.example\.com\/logo\.png"/);

    const urlLines = body.split('\n').filter((l) => l && !l.startsWith('#'));
    assert.equal(urlLines.length, 2);
    for (const line of urlLines) {
      assert.ok(line.startsWith('https://iptv.example.com/'), line);
      assert.match(line, /[?&]gw_token=[A-Za-z0-9_-]{20,}/);
    }
    assert.match(urlLines[1], /^https:\/\/iptv\.example\.com\/CCTV\/CCTV-1\?fcc=124\.75\.25\.211%3A7777&gw_token=/);

    const up = ctx.upstream.lastRequest();
    assert.equal(up.path, '/playlist.m3u');
    assert.equal(up.headers.cookie, 'r2h-token=upstream-secret-123');
    assert.equal(up.headers.authorization, undefined);

    // Token from the playlist matches the derived token and can play the stream.
    const token = new URL(urlLines[1]).searchParams.get('gw_token');
    assert.equal(token, ctx.gw.config.playbackToken);
    const stream = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-1?fcc=124.75.25.211%3A7777&gw_token=${token}`);
    assert.equal(stream.status, 200);
    assert.equal(stream.headers.get('content-type'), 'video/mp2t');
    assert.equal(await stream.text(), 'TS-DATA:/CCTV/CCTV-1?fcc=124.75.25.211%3A7777');
    const upStream = ctx.upstream.lastRequest();
    assert.equal(upStream.url, '/CCTV/CCTV-1?fcc=124.75.25.211%3A7777');
    assert.equal(upStream.headers.cookie, 'r2h-token=upstream-secret-123');
    assert.equal(upStream.headers.authorization, undefined);
    assert.equal(upStream.headers['accept-encoding'], 'identity');

    // Chinese percent-encoded channels work too.
    const cnPath = '/4K%E8%B6%85%E9%AB%98%E6%B8%85/CCTV-4K%20%E8%B6%85%E9%AB%98%E6%B8%85%2850fps%29';
    const cn = await fetch(`${ctx.gw.baseUrl}${cnPath}?gw_token=${token}`);
    assert.equal(cn.status, 200);
    assert.equal(await cn.text(), `TS-DATA:${cnPath}`);

    // EPG URL from the playlist is allowed with the token.
    const epg = await fetch(`${ctx.gw.baseUrl}/epg.xml.gz?gw_token=${token}`);
    assert.equal(epg.status, 200);
    assert.equal(await epg.text(), 'EPGDATA');

    // Token can fetch the playlist itself (needed when a player refreshes it).
    const playlistViaToken = await fetch(`${ctx.gw.baseUrl}/playlist.m3u?gw_token=${token}`);
    assert.equal(playlistViaToken.status, 200);
  } finally {
    await ctx.close();
  }
});

test('playback token is least-privilege: no admin, no unknown paths, read-only', async () => {
  const ctx = await setup();
  const token = ctx.gw.config.playbackToken;
  try {
    const status = await fetch(`${ctx.gw.baseUrl}/status?gw_token=${token}`);
    assert.equal(status.status, 403);
    const player = await fetch(`${ctx.gw.baseUrl}/player?gw_token=${token}`);
    assert.equal(player.status, 403);
    const unknown = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-2?gw_token=${token}`);
    assert.equal(unknown.status, 403);
    const api = await fetch(`${ctx.gw.baseUrl}/status/api/reload-config`, {
      method: 'POST', headers: { 'content-type': 'application/json' }, body: '{}',
      // token only in query, method must be rejected before scope check
    });
    assert.equal(api.status, 401);
    const apiWithToken = await fetch(`${ctx.gw.baseUrl}/status/api/reload-config?gw_token=${token}`, { method: 'POST' });
    assert.equal(apiWithToken.status, 403);
    assert.equal(ctx.upstream.requests.filter((r) => r.path !== '/playlist.m3u').length, 0);

    // Invalid token is 401, never 403 (existence of paths is not probed).
    const invalid = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-1?gw_token=${token}x`);
    assert.equal(invalid.status, 401);
  } finally {
    await ctx.close();
  }
});

test('changing the password rotates session cookies and playback tokens', async () => {
  const ctx = await setup();
  try {
    const oldToken = ctx.gw.config.playbackToken;
    const otherCfg = loadConfig(baseEnv(ctx.upstream.origin, { AUTH_PASSWORD: 'another-strong-password' }));
    assert.notEqual(otherCfg.playbackToken, oldToken);
    assert.notEqual(otherCfg.sessionKey.toString('hex'), ctx.gw.config.sessionKey.toString('hex'));
  } finally {
    await ctx.close();
  }
});

test('playlist-derived allowed paths follow playlist updates', async () => {
  const ctx = await setup();
  const token = ctx.gw.config.playbackToken;
  try {
    // Warm the cache with v1 (playlist lists CCTV-1 only).
    const before = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-2?gw_token=${token}`);
    assert.equal(before.status, 403);

    // Upstream adds CCTV-2, but the cached allow-list has not expired.
    ctx.upstream.setVersion(2);
    const stillForbidden = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-2?gw_token=${token}`);
    assert.equal(stillForbidden.status, 403);

    // Refreshing the playlist through an authenticated request refreshes the allow-list.
    const playlist = await fetch(`${ctx.gw.baseUrl}/playlist.m3u`, { headers: { authorization: BASIC_OK } });
    assert.match(await playlist.text(), /CCTV-2/);
    const allowed = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-2?gw_token=${token}`);
    assert.equal(allowed.status, 200);
  } finally {
    await ctx.close();
  }
});

test('allowed paths expire after the cache TTL', async () => {
  const ctx = await setup({ PLAYLIST_CACHE_SECONDS: '0.05' });
  const token = ctx.gw.config.playbackToken;
  try {
    assert.equal((await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-1?gw_token=${token}`)).status, 200);
    ctx.upstream.setVersion(2);
    await new Promise((r) => setTimeout(r, 90));
    const res = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-2?gw_token=${token}`);
    assert.equal(res.status, 200);
  } finally {
    await ctx.close();
  }
});

test('unavailable upstream playlist yields 502 for playlist and 503 for token-only stream checks', async () => {
  const ctx = await setup({ PLAYLIST_CACHE_SECONDS: '0' });
  const token = ctx.gw.config.playbackToken;
  try {
    await ctx.upstream.close();
    const playlist = await fetch(`${ctx.gw.baseUrl}/playlist.m3u`, { headers: { authorization: BASIC_OK } });
    assert.equal(playlist.status, 502);
    const stream = await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-1?gw_token=${token}`);
    assert.equal(stream.status, 503);
    // Admin scope with Basic still attempts upstream and reports 502 rather than leaking.
    const status = await fetch(`${ctx.gw.baseUrl}/status`, { headers: { authorization: BASIC_OK } });
    assert.equal(status.status, 502);
  } finally {
    await ctx.gw.close();
  }
});

/* ------------------------------------------------------------------ */
/* streaming behaviour                                                 */
/* ------------------------------------------------------------------ */

test('streams are forwarded chunk-by-chunk without buffering', async () => {
  const ctx = await setup();
  try {
    const res = await fetch(`${ctx.gw.baseUrl}/slow`, { headers: { authorization: BASIC_OK } });
    assert.equal(res.status, 200);
    const reader = res.body.getReader();
    const first = await reader.read();
    const firstText = Buffer.from(first.value).toString('utf8');
    assert.equal(firstText, 'CHUNK1', 'first chunk must arrive before upstream finishes');
    const second = await reader.read();
    const secondText = Buffer.from(second.value).toString('utf8');
    assert.equal(secondText, 'CHUNK2');
    const done = await reader.read();
    assert.equal(done.done, true);
  } finally {
    await ctx.close();
  }
});

test('access logs never contain query strings (no token leakage)', async () => {
  const ctx = await setup();
  const token = ctx.gw.config.playbackToken;
  try {
    await fetch(`${ctx.gw.baseUrl}/CCTV/CCTV-1?gw_token=${token}`);
    await fetch(`${ctx.gw.baseUrl}/login?next=%2Fstatus`);
    await new Promise((r) => setTimeout(r, 20));
    const text = JSON.stringify(ctx.gw.logs);
    assert.ok(ctx.gw.logs.length >= 2);
    assert.ok(!text.includes(token), 'playback token must not be logged');
    assert.ok(!text.includes('gw_token'), 'query string must not be logged');
    const access = ctx.gw.logs.find((l) => l.event === 'access' && l.path === '/CCTV/CCTV-1');
    assert.ok(access);
    assert.equal(access.auth, 'token');
    assert.equal(access.scope, 'playback');
    assert.equal(access.status, 200);
  } finally {
    await ctx.close();
  }
});
