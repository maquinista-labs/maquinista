package main

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRateLimiterPrunesStaleKeys(t *testing.T) {
	l := NewRateLimiter(5, time.Minute)
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }

	for i := 0; i < 100; i++ {
		l.Allow(fmt.Sprintf("k%d", i))
	}
	if len(l.buckets) != 100 {
		t.Fatalf("buckets = %d; want 100", len(l.buckets))
	}

	now = now.Add(2 * time.Minute)
	if !l.Allow("fresh") {
		t.Fatal("fresh key rejected")
	}
	if len(l.buckets) != 1 {
		t.Fatalf("stale buckets retained: %d; want 1", len(l.buckets))
	}
	if _, ok := l.buckets["k0"]; ok {
		t.Fatal("stale key k0 was not evicted")
	}
}

func TestRateLimiterBounded(t *testing.T) {
	l := NewRateLimiter(1, time.Hour)
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }

	for i := 0; i < maxRateLimitKeys+50; i++ {
		l.Allow(fmt.Sprintf("k%d", i))
	}
	if len(l.buckets) > maxRateLimitKeys {
		t.Fatalf("buckets = %d; want <= %d", len(l.buckets), maxRateLimitKeys)
	}
}

func TestClientIPRespectsTrustedProxyChain(t *testing.T) {
	trusted, err := parseTrustedProxies("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.2.3.4")
	if got := clientIP(req, trusted); got != "203.0.113.9" {
		t.Fatalf("clientIP = %q; want 203.0.113.9", got)
	}

	// A client-supplied leftmost value must not replace the real rightmost
	// untrusted hop (the edge appends the actual client address).
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.9")
	if got := clientIP(req, trusted); got != "203.0.113.9" {
		t.Fatalf("spoofed XFF = %q; want 203.0.113.9", got)
	}

	// Untrusted direct peers cannot select a forwarding header at all.
	req.RemoteAddr = "198.51.100.7:4321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := clientIP(req, trusted); got != "198.51.100.7" {
		t.Fatalf("untrusted peer = %q; want 198.51.100.7", got)
	}
}
