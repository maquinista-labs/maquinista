// In-memory sliding-window limiter. The router is stateless by design; a
// per-replica in-memory window is the right granularity for this edge. If
// horizontal scaling ever needs a shared budget, that belongs upstream.
package main

import (
	"sync"
	"time"
)

type RateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	buckets map[string][]time.Time
	now     func() time.Time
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

	b := l.buckets[key]
	fresh := make([]time.Time, 0, len(b)+1)
	for _, t := range b {
		if t.After(cutoff) {
			fresh = append(fresh, t)
		}
	}
	if len(fresh) >= l.limit {
		l.buckets[key] = fresh
		return false
	}
	fresh = append(fresh, now)
	l.buckets[key] = fresh
	return true
}

// Reset is for tests and explicit operator resets only.
func (l *RateLimiter) Reset() {
	l.mu.Lock()
	l.buckets = make(map[string][]time.Time)
	l.mu.Unlock()
}
