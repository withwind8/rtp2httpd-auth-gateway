package main

import (
	"sync"
	"time"
)

// rateLimiter is a per-IP brute-force limiter for password attempts (login
// form + HTTP Basic). In-memory only: a process restart resets counters, which
// is acceptable for a single-instance home gateway.
type rateLimiter struct {
	mu          sync.Mutex
	maxAttempts int
	window      time.Duration
	lockout     time.Duration
	maxEntries  int
	entries     map[string]*rateEntry
}

type rateEntry struct {
	failures    []int64 // unix milliseconds
	lockedUntil int64   // unix milliseconds, 0 when not locked
}

func newRateLimiter(maxAttempts int, window, lockout time.Duration, maxEntries int) *rateLimiter {
	return &rateLimiter{
		maxAttempts: maxAttempts,
		window:      window,
		lockout:     lockout,
		maxEntries:  maxEntries,
		entries:     make(map[string]*rateEntry),
	}
}

func (rl *rateLimiter) entryLocked(ip string, nowMs int64, create bool) *rateEntry {
	e := rl.entries[ip]
	if e == nil {
		if !create {
			return nil
		}
		e = &rateEntry{}
		rl.entries[ip] = e
	}
	if e.lockedUntil <= nowMs {
		e.lockedUntil = 0
	}
	return e
}

// retryAfter returns seconds until the IP may try again, or 0 when not locked.
func (rl *rateLimiter) retryAfter(ip string, now time.Time) int {
	nowMs := now.UnixMilli()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	e := rl.entryLocked(ip, nowMs, false)
	if e == nil || e.lockedUntil <= nowMs {
		return 0
	}
	secs := (e.lockedUntil - nowMs + 999) / 1000
	if secs < 1 {
		secs = 1
	}
	return int(secs)
}

func (rl *rateLimiter) recordFailure(ip string, now time.Time) {
	nowMs := now.UnixMilli()
	cutoff := nowMs - rl.window.Milliseconds()
	rl.mu.Lock()
	defer rl.mu.Unlock()
	e := rl.entryLocked(ip, nowMs, true)
	kept := e.failures[:0]
	for _, t := range e.failures {
		if t > cutoff {
			kept = append(kept, t)
		}
	}
	e.failures = append(kept, nowMs)
	if len(e.failures) >= rl.maxAttempts {
		e.lockedUntil = nowMs + rl.lockout.Milliseconds()
		e.failures = nil
	}
	rl.pruneLocked(nowMs)
}

func (rl *rateLimiter) reset(ip string) {
	rl.mu.Lock()
	delete(rl.entries, ip)
	rl.mu.Unlock()
}

func (rl *rateLimiter) pruneLocked(nowMs int64) {
	if len(rl.entries) <= rl.maxEntries {
		return
	}
	cutoff := nowMs - rl.window.Milliseconds()
	for ip, e := range rl.entries {
		if len(rl.entries) <= rl.maxEntries {
			break
		}
		stale := e.lockedUntil <= nowMs
		if stale {
			for _, t := range e.failures {
				if t > cutoff {
					stale = false
					break
				}
			}
		}
		if stale {
			delete(rl.entries, ip)
		}
	}
	for len(rl.entries) > rl.maxEntries {
		for ip := range rl.entries {
			delete(rl.entries, ip)
			break
		}
	}
}
