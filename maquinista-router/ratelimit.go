// In-memory sliding-window limiter. The router is stateless by design; a
// per-replica in-memory window is the right granularity for this edge. If
// horizontal scaling ever needs a shared budget, that belongs upstream.
package main

import (
	"sync"
	"time"
)

// maxRateLimitKeys bounds memory when clients rotate addresses. Stale keys are
// swept at most once per window; if a flood still fills the map inside one
// window, the least-recently-used key is evicted to make room.
const maxRateLimitKeys = 10_000

type RateLimiter struct {
	mu        sync.Mutex
	limit     int
	window    time.Duration
	buckets   map[string][]time.Time
	lastSweep time.Time
	rejected  uint64
	now       func() time.Time
}

func NewRateLimiter(limit int, per time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 1
	}
	return &RateLimiter{
		limit:   limit,
		window:  per,
		buckets: make(map[string][]time.Time),
		now:     time.Now,
	}
}

// Allow records one hit for key and reports whether it is inside budget.
func (l *RateLimiter) Allow(key string) bool {
	now := l.now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.lastSweep.IsZero() || now.Before(l.lastSweep) || now.Sub(l.lastSweep) >= l.window {
		l.sweepLocked(cutoff)
		l.lastSweep = now
	}

	b := l.buckets[key]
	fresh := make([]time.Time, 0, len(b)+1)
	for _, t := range b {
		if t.After(cutoff) {
			fresh = append(fresh, t)
		}
	}
	if len(fresh) >= l.limit {
		l.buckets[key] = fresh
		l.rejected++
		return false
	}
	if _, exists := l.buckets[key]; !exists && len(l.buckets) >= maxRateLimitKeys {
		l.evictOldestLocked()
	}
	fresh = append(fresh, now)
	l.buckets[key] = fresh
	return true
}

// sweepLocked drops buckets with no timestamp left in the current window.
func (l *RateLimiter) sweepLocked(cutoff time.Time) {
	for key, b := range l.buckets {
		fresh := b[:0]
		for _, t := range b {
			if t.After(cutoff) {
				fresh = append(fresh, t)
			}
		}
		if len(fresh) == 0 {
			delete(l.buckets, key)
			continue
		}
		l.buckets[key] = fresh
	}
}

// evictOldestLocked removes the bucket whose most recent hit is oldest. This
// is a hard memory bound; evicting an active bucket can only make the limiter
// more permissive for that key, never lock out unrelated clients.
func (l *RateLimiter) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for key, b := range l.buckets {
		if len(b) == 0 {
			delete(l.buckets, key)
			continue
		}
		last := b[len(b)-1]
		if oldestKey == "" || last.Before(oldest) {
			oldestKey = key
			oldest = last
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}

// Limit and Window describe the budget for a rejection log line.
func (l *RateLimiter) Limit() int { return l.limit }

func (l *RateLimiter) Window() time.Duration { return l.window }

// Rejections is the process-lifetime count for this budget. It is exposed on
// /readyz and carried in every rejection log line so a silent 429 is visible.
func (l *RateLimiter) Rejections() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rejected
}

// Reset is for tests and explicit operator resets only.
func (l *RateLimiter) Reset() {
	l.mu.Lock()
	l.buckets = make(map[string][]time.Time)
	l.lastSweep = time.Time{}
	l.rejected = 0
	l.mu.Unlock()
}
