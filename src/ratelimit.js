/**
 * Per-IP brute-force limiter for password attempts (login form + HTTP Basic).
 * In-memory only: a process restart resets counters, which is acceptable for
 * a single-instance home gateway.
 */
export class RateLimiter {
  constructor({ maxAttempts, windowMs, lockoutMs, maxEntries = 4096 }) {
    this.maxAttempts = maxAttempts;
    this.windowMs = windowMs;
    this.lockoutMs = lockoutMs;
    this.maxEntries = maxEntries;
    this.entries = new Map();
  }

  #entry(ip, now, create) {
    let e = this.entries.get(ip);
    if (!e) {
      if (!create) return null;
      e = { failures: [], lockedUntil: 0 };
      this.entries.set(ip, e);
    }
    if (e.lockedUntil <= now) e.lockedUntil = 0;
    return e;
  }

  /** Returns seconds until the IP may try again, or 0 when not locked out. */
  retryAfter(ip, now) {
    const e = this.#entry(ip, now, false);
    if (!e || e.lockedUntil <= now) return 0;
    return Math.max(1, Math.ceil((e.lockedUntil - now) / 1000));
  }

  recordFailure(ip, now) {
    const e = this.#entry(ip, now, true);
    const cutoff = now - this.windowMs;
    e.failures = e.failures.filter((t) => t > cutoff);
    e.failures.push(now);
    if (e.failures.length >= this.maxAttempts) {
      e.lockedUntil = now + this.lockoutMs;
      e.failures = [];
    }
    this.#prune(now);
  }

  reset(ip) {
    this.entries.delete(ip);
  }

  #prune(now) {
    if (this.entries.size <= this.maxEntries) return;
    for (const [ip, e] of this.entries) {
      const stale = e.lockedUntil <= now && e.failures.every((t) => t <= now - this.windowMs);
      if (stale) this.entries.delete(ip);
      if (this.entries.size <= this.maxEntries) break;
    }
    // Hard cap: drop oldest entries if still too many.
    while (this.entries.size > this.maxEntries) {
      const oldest = this.entries.keys().next().value;
      this.entries.delete(oldest);
    }
  }
}
