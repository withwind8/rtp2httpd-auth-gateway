import crypto from 'node:crypto';

/** Constant-time string comparison that does not leak length (compares SHA-256 digests). */
export function safeEqualStr(a, b) {
  const da = crypto.createHash('sha256').update(String(a), 'utf8').digest();
  const db = crypto.createHash('sha256').update(String(b), 'utf8').digest();
  return crypto.timingSafeEqual(da, db);
}

/** Verify username + password in constant time (both comparisons always run). */
export function verifyCredentials(user, pass, config) {
  const userOk = safeEqualStr(user, config.authUser);
  const passOk = safeEqualStr(pass, config.authPassword);
  return userOk & passOk ? true : false;
}

/** Create a signed, stateless session cookie value: base64url("exp\nuser").hmac */
export function signSession(config, nowMs) {
  const exp = Math.floor(nowMs / 1000) + config.sessionTtlSeconds;
  const payload = Buffer.from(`${exp}\n${config.authUser}`, 'utf8').toString('base64url');
  const sig = crypto.createHmac('sha256', config.sessionKey).update(payload).digest('base64url');
  return `${payload}.${sig}`;
}

export function verifySession(config, value, nowMs) {
  if (typeof value !== 'string' || value.length === 0 || value.length > 512) return false;
  const dot = value.indexOf('.');
  if (dot <= 0 || dot !== value.lastIndexOf('.')) return false;
  const payload = value.slice(0, dot);
  const sig = value.slice(dot + 1);
  const expected = crypto.createHmac('sha256', config.sessionKey).update(payload).digest();
  let given;
  try {
    given = Buffer.from(sig, 'base64url');
  } catch {
    return false;
  }
  if (given.length !== expected.length || !crypto.timingSafeEqual(given, expected)) return false;

  const raw = Buffer.from(payload, 'base64url').toString('utf8');
  const nl = raw.indexOf('\n');
  if (nl < 0) return false;
  const exp = Number(raw.slice(0, nl));
  const user = raw.slice(nl + 1);
  if (!Number.isInteger(exp) || exp <= Math.floor(nowMs / 1000)) return false;
  return safeEqualStr(user, config.authUser);
}

export function parseCookies(header) {
  const out = Object.create(null);
  if (typeof header !== 'string') return out;
  for (const part of header.split(';')) {
    const i = part.indexOf('=');
    if (i < 0) continue;
    const name = part.slice(0, i).trim();
    if (!name || name in out) continue;
    let value = part.slice(i + 1).trim();
    if (value.length >= 2 && value.startsWith('"') && value.endsWith('"')) value = value.slice(1, -1);
    out[name] = value;
  }
  return out;
}

export function buildSessionCookie(config, value, { secure, maxAgeSeconds }) {
  const parts = [
    `${config.cookieName}=${value}`,
    'Path=/',
    'HttpOnly',
    'SameSite=Lax',
    `Max-Age=${maxAgeSeconds}`,
  ];
  if (secure) parts.push('Secure');
  return parts.join('; ');
}

export function buildClearSessionCookie(config, { secure }) {
  const parts = [
    `${config.cookieName}=`,
    'Path=/',
    'HttpOnly',
    'SameSite=Lax',
    'Max-Age=0',
  ];
  if (secure) parts.push('Secure');
  return parts.join('; ');
}

export function parseBasicAuth(header) {
  if (typeof header !== 'string') return null;
  const m = /^Basic\s+([A-Za-z0-9+/=]+)\s*$/i.exec(header.trim());
  if (!m) return null;
  let decoded;
  try {
    decoded = Buffer.from(m[1], 'base64').toString('utf8');
  } catch {
    return null;
  }
  const colon = decoded.indexOf(':');
  if (colon < 0) return null;
  return { user: decoded.slice(0, colon), pass: decoded.slice(colon + 1) };
}
