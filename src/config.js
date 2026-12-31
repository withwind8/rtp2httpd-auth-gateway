import fs from 'node:fs';
import crypto from 'node:crypto';

export const VERSION = '1.0.0';

function readEnvOrFile(env, name) {
  const file = env[`${name}_FILE`];
  if (file) return fs.readFileSync(file, 'utf8').replace(/\r?\n$/, '');
  return env[name] ?? '';
}

function parseBool(value, fallback) {
  if (value === undefined || value === '') return fallback;
  return ['1', 'true', 'yes', 'on'].includes(String(value).trim().toLowerCase());
}

function parseIntEnv(env, name, fallback, { min = 0, max = Number.MAX_SAFE_INTEGER } = {}) {
  const raw = env[name];
  if (raw === undefined || raw === '') return fallback;
  const n = Number(raw);
  if (!Number.isInteger(n) || n < min || n > max) {
    throw new Error(`${name} must be an integer between ${min} and ${max}`);
  }
  return n;
}

function parseNumberEnv(env, name, fallback, { min = 0 } = {}) {
  const raw = env[name];
  if (raw === undefined || raw === '') return fallback;
  const n = Number(raw);
  if (!Number.isFinite(n) || n < min) {
    throw new Error(`${name} must be a number >= ${min}`);
  }
  return n;
}

/**
 * Load and validate configuration from environment variables.
 * Secrets are never logged or included in returned error messages.
 */
export function loadConfig(env = process.env) {
  const authUser = (env.AUTH_USER || 'iptv').trim();
  if (!/^[^\s:]{1,64}$/.test(authUser)) {
    throw new Error('AUTH_USER must be 1-64 characters and must not contain whitespace or ":"');
  }

  const authPassword = readEnvOrFile(env, 'AUTH_PASSWORD');
  if (authPassword.length < 8) {
    throw new Error('AUTH_PASSWORD (or AUTH_PASSWORD_FILE) is required and must be at least 8 characters');
  }

  const upstreamRaw = (env.UPSTREAM_URL || 'http://192.168.1.100:5140').trim().replace(/\/+$/, '');
  let upstream;
  try {
    upstream = new URL(upstreamRaw);
  } catch {
    throw new Error('UPSTREAM_URL must be a valid http(s) URL');
  }
  if (upstream.protocol !== 'http:' && upstream.protocol !== 'https:') {
    throw new Error('UPSTREAM_URL must use http:// or https://');
  }

  let publicBaseUrl = (env.PUBLIC_BASE_URL || '').trim().replace(/\/+$/, '');
  if (publicBaseUrl) {
    let pub;
    try {
      pub = new URL(publicBaseUrl);
    } catch {
      throw new Error('PUBLIC_BASE_URL must be a valid http(s) URL');
    }
    if ((pub.protocol !== 'http:' && pub.protocol !== 'https:') || (pub.pathname !== '/' && pub.pathname !== '')) {
      throw new Error('PUBLIC_BASE_URL must be an origin such as https://iptv.example.com (no path)');
    }
    publicBaseUrl = pub.origin;
  }

  const tokenParam = (env.TOKEN_PARAM || 'gw_token').trim();
  if (!/^[A-Za-z0-9_-]{1,32}$/.test(tokenParam)) {
    throw new Error('TOKEN_PARAM must match [A-Za-z0-9_-]{1,32}');
  }

  const sessionTtlSeconds = parseIntEnv(env, 'SESSION_TTL_SECONDS', 7 * 24 * 3600, { min: 60 });
  const listenHost = (env.LISTEN_HOST || '0.0.0.0').trim();
  const port = parseIntEnv(env, 'PORT', 8080, { min: 1, max: 65535 });

  const cookieSecureRaw = (env.COOKIE_SECURE || 'auto').trim().toLowerCase();
  if (!['auto', 'always', 'never'].includes(cookieSecureRaw)) {
    throw new Error('COOKIE_SECURE must be one of: auto, always, never');
  }

  const cookieName = (env.COOKIE_NAME || 'iptv_session').trim();
  if (!/^[A-Za-z0-9_-]{1,64}$/.test(cookieName)) {
    throw new Error('COOKIE_NAME must match [A-Za-z0-9_-]{1,64}');
  }

  const tlsCertFile = (env.TLS_CERT_FILE || '').trim();
  const tlsKeyFile = (env.TLS_KEY_FILE || '').trim();
  if (Boolean(tlsCertFile) !== Boolean(tlsKeyFile)) {
    throw new Error('TLS_CERT_FILE and TLS_KEY_FILE must be set together');
  }

  const upstreamToken = readEnvOrFile(env, 'UPSTREAM_TOKEN');

  // Derive keys and the deterministic playback token from the password.
  // Changing the password invalidates all sessions and all embedded stream URLs.
  const rootKey = crypto.scryptSync(
    `${authPassword}\n${authUser}`,
    'rtp2httpd-auth-gateway/v1',
    32,
    { N: 16384, r: 8, p: 1 },
  );
  const sessionKey = crypto.createHmac('sha256', rootKey).update('session-v1').digest();
  const playbackToken = crypto.createHmac('sha256', rootKey).update('playback-v1').digest('base64url');

  return Object.freeze({
    authUser,
    authPassword,
    upstreamUrl: upstream.origin + (upstream.pathname === '/' ? '' : upstream.pathname.replace(/\/+$/, '')),
    upstreamOrigin: upstream.origin,
    publicBaseUrl,
    tokenParam,
    listenHost,
    port,
    sessionTtlSeconds,
    cookieName,
    cookieSecure: cookieSecureRaw,
    trustProxy: parseBool(env.TRUST_PROXY, true),
    realm: (env.AUTH_REALM || 'rtp2httpd').replace(/["\\]/g, ''),
    upstreamToken,
    playlistCacheMs: Math.round(parseNumberEnv(env, 'PLAYLIST_CACHE_SECONDS', 60, { min: 0 }) * 1000),
    upstreamTimeoutMs: parseIntEnv(env, 'UPSTREAM_TIMEOUT_MS', 8000, { min: 500, max: 120000 }),
    login: Object.freeze({
      maxAttempts: parseIntEnv(env, 'LOGIN_MAX_ATTEMPTS', 5, { min: 1, max: 1000 }),
      windowMs: parseIntEnv(env, 'LOGIN_WINDOW_SECONDS', 900, { min: 10, max: 86400 }) * 1000,
      lockoutMs: parseIntEnv(env, 'LOGIN_LOCKOUT_SECONDS', 900, { min: 10, max: 86400 }) * 1000,
    }),
    tlsCertFile,
    tlsKeyFile,
    sessionKey,
    playbackToken,
  });
}
