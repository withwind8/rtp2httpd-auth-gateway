/**
 * Playlist helpers: rewrite rtp2httpd M3U output so that every URL points to
 * the public (HTTPS) origin of this gateway and carries the playback token.
 */

export function decodeSafe(value) {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}

/** Remove one query parameter from a raw query string, preserving all others verbatim. */
export function stripQueryParam(rawQuery, name) {
  if (!rawQuery) return '';
  const kept = [];
  for (const segment of rawQuery.split('&')) {
    if (segment === '') continue;
    const eq = segment.indexOf('=');
    const rawKey = eq < 0 ? segment : segment.slice(0, eq);
    const key = decodeSafe(rawKey.replace(/\+/g, ' '));
    if (key === name) continue;
    kept.push(segment);
  }
  return kept.join('&');
}

/** Remove one query parameter from a URL (absolute or relative), keeping the rest verbatim. */
export function stripQueryParamFromUrl(url, name) {
  if (typeof url !== 'string' || !url.includes('?')) return url;
  const hashIdx = url.indexOf('#');
  const hash = hashIdx >= 0 ? url.slice(hashIdx) : '';
  const beforeHash = hashIdx >= 0 ? url.slice(0, hashIdx) : url;
  const qIdx = beforeHash.indexOf('?');
  const base = beforeHash.slice(0, qIdx);
  const query = stripQueryParam(beforeHash.slice(qIdx + 1), name);
  return query ? `${base}?${query}${hash}` : `${base}${hash}`;
}

/** Append (or replace) a query parameter on a URL string without re-encoding the URL. */
export function addTokenParam(url, token, param) {
  const hashIdx = url.indexOf('#');
  const hash = hashIdx >= 0 ? url.slice(hashIdx) : '';
  const beforeHash = hashIdx >= 0 ? url.slice(0, hashIdx) : url;
  const qIdx = beforeHash.indexOf('?');
  const base = qIdx >= 0 ? beforeHash.slice(0, qIdx) : beforeHash;
  const query = qIdx >= 0 ? stripQueryParam(beforeHash.slice(qIdx + 1), param) : '';
  return `${base}?${query ? `${query}&` : ''}${param}=${token}${hash}`;
}

/** Return the path + query part of an absolute http(s) URL, or "/" when absent. */
export function pathAndQueryOf(url) {
  const m = /^https?:\/\/[^/?#]+([^#]*)/i.exec(url);
  if (!m) return '/';
  const rest = m[1] || '/';
  return rest.startsWith('/') ? rest : `/${rest}`;
}

function hostOfAbsoluteUrl(url) {
  const m = /^https?:\/\/([^/?#]+)/i.exec(url);
  return m ? m[1].toLowerCase() : '';
}

function rewriteAttributeValue(value, options) {
  const { publicOrigin, upstreamHosts, publicHost, token, tokenParam } = options;
  const trimmed = value;
  if (trimmed === '') return value;
  if (trimmed.startsWith('/') && !trimmed.startsWith('//')) {
    return addTokenParam(publicOrigin + trimmed, token, tokenParam);
  }
  if (/^https?:\/\//i.test(trimmed)) {
    const host = hostOfAbsoluteUrl(trimmed);
    if (upstreamHosts.has(host)) {
      const rest = trimmed.replace(/^https?:\/\/[^/?#]+/i, '');
      const normalized = rest.startsWith('/') ? rest : `/${rest}`;
      return addTokenParam(publicOrigin + normalized, token, tokenParam);
    }
    if (publicHost && host === publicHost) {
      return addTokenParam(publicOrigin + pathAndQueryOf(trimmed), token, tokenParam);
    }
  }
  // External URLs (e.g. tvg-logo, third-party EPG) are left untouched.
  return value;
}

function rewriteUrlLine(trimmed, options) {
  const { publicOrigin, token, tokenParam } = options;
  if (trimmed.startsWith('/') && !trimmed.startsWith('//')) {
    return addTokenParam(publicOrigin + trimmed, token, tokenParam);
  }
  if (/^https?:\/\//i.test(trimmed)) {
    return addTokenParam(publicOrigin + pathAndQueryOf(trimmed), token, tokenParam);
  }
  if (/^\/\/[^/?#]/.test(trimmed)) {
    const rest = trimmed.replace(/^\/\/[^/?#]+/i, '');
    const normalized = rest.startsWith('/') ? rest : `/${rest}`;
    return addTokenParam(publicOrigin + normalized, token, tokenParam);
  }
  if (/^[a-z][a-z0-9+.-]*:/i.test(trimmed)) {
    // Non-HTTP schemes (rtp://, rtsp://, ...) are not reachable through the gateway.
    return trimmed;
  }
  // Relative path (e.g. "Group/Channel" or "./x")
  const rel = trimmed.replace(/^\.\//, '').replace(/^\/+/, '');
  return addTokenParam(`${publicOrigin}/${rel}`, token, tokenParam);
}

/**
 * @param {string} text  raw M3U from rtp2httpd
 * @param {{publicOrigin:string, upstreamOrigin:string, upstreamHosts:Set<string>,
 *          publicHost:string, token:string, tokenParam:string}} options
 */
export function transformPlaylist(text, options) {
  const lines = text.split('\n');
  const out = [];
  for (const rawLine of lines) {
    const eol = rawLine.endsWith('\r') ? '\r' : '';
    const line = eol ? rawLine.slice(0, -1) : rawLine;
    let outLine = line;
    if (line.startsWith('#')) {
      outLine = line.replace(
        /\b(x-tvg-url|url-tvg|catchup-source)="([^"]*)"/gi,
        (_m, name, value) => `${name}="${rewriteAttributeValue(value, options)}"`,
      );
    } else if (line.trim() !== '') {
      outLine = rewriteUrlLine(line.trim(), options);
    }
    out.push(outLine + eol);
  }
  return out.join('\n');
}

function addPath(set, pathWithQuery) {
  if (!pathWithQuery) return;
  let p = pathWithQuery.split('#')[0].split('?')[0];
  if (!p.startsWith('/')) p = `/${p}`;
  if (p === '') return;
  set.add(p);
  const decoded = decodeSafe(p);
  if (decoded !== p) set.add(decoded);
}

function addPathFromValue(set, value) {
  const v = String(value || '').trim();
  if (!v) return;
  if (/^https?:\/\//i.test(v)) {
    addPath(set, pathAndQueryOf(v));
  } else if (v.startsWith('//')) {
    const rest = v.replace(/^\/\/[^/?#]+/i, '');
    addPath(set, rest.startsWith('/') ? rest : `/${rest}`);
  } else if (/^[a-z][a-z0-9+.-]*:/i.test(v)) {
    // Ignore non-HTTP schemes.
  } else if (v.startsWith('/')) {
    addPath(set, v);
  } else if (!v.startsWith('#')) {
    addPath(set, `/${v.replace(/^\.\//, '')}`);
  }
}

/**
 * Extract every playback path referenced by a raw rtp2httpd playlist:
 * channel URL lines plus x-tvg-url / url-tvg EPG endpoints.
 */
export function parsePlaylistInfo(text) {
  const paths = new Set();
  for (const rawLine of String(text || '').split('\n')) {
    const line = rawLine.replace(/\r$/, '');
    if (line.startsWith('#')) {
      const re = /\b(x-tvg-url|url-tvg)="([^"]*)"/gi;
      let m;
      while ((m = re.exec(line)) !== null) addPathFromValue(paths, m[2]);
    } else if (line.trim() !== '') {
      addPathFromValue(paths, line.trim());
    }
  }
  return { paths };
}
