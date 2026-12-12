package api

import (
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// SlidingWindowLimiter enforces a per-key sliding-window rate limit.
type SlidingWindowLimiter struct {
	mu      sync.Mutex
	maxHits int
	window  time.Duration
	hits    map[string][]time.Time
	nowFn   func() time.Time
}

func NewSlidingWindowLimiter(maxHits int, window time.Duration) *SlidingWindowLimiter {
	return &SlidingWindowLimiter{
		maxHits: maxHits,
		window:  window,
		hits:    make(map[string][]time.Time),
		nowFn:   func() time.Time { return time.Now().UTC() },
	}
}

// Allow checks and records an attempt for key. Returns (allowed, retryAfterSeconds).
func (l *SlidingWindowLimiter) Allow(key string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowFn()
	cutoff := now.Add(-l.window)

	existing := l.hits[key]
	pruned := existing[:0]
	for _, t := range existing {
		if t.After(cutoff) {
			pruned = append(pruned, t)
		}
	}

	if len(pruned) >= l.maxHits {
		l.hits[key] = pruned
		retryAfter := int(math.Ceil(pruned[0].Add(l.window).Sub(now).Seconds()))
		if retryAfter < 1 {
			retryAfter = 1
		}
		return false, retryAfter
	}

	pruned = append(pruned, now)
	l.hits[key] = pruned
	return true, 0
}

// ClientIP extracts the client IP from r.RemoteAddr (or X-Forwarded-For when trusted).
func ClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if idx := strings.Index(xff, ","); idx > 0 {
				return strings.TrimSpace(xff[:idx])
			}
			return xff
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
