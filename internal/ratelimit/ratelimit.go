// Package ratelimit implements a small in-process fixed-window rate limiter.
package ratelimit

import (
	"sync"
	"time"
)

type bucket struct {
	start int64
	count int
}

// Limiter enforces at most limit requests per windowSeconds for each key.
type Limiter struct {
	mu      sync.Mutex
	limit   int
	window  int64
	buckets map[string]*bucket
	now     func() time.Time
	ops     int
}

// New creates a Limiter. now may be nil (defaults to time.Now).
func New(limit int, windowSeconds int64, now func() time.Time) *Limiter {
	if windowSeconds <= 0 {
		windowSeconds = 60
	}
	if now == nil {
		now = time.Now
	}
	return &Limiter{
		limit:   limit,
		window:  windowSeconds,
		buckets: make(map[string]*bucket),
		now:     now,
	}
}

// Allow records a request for key and reports whether it is within the limit.
// When denied, retryAfter is the number of seconds until the window resets.
func (l *Limiter) Allow(key string) (allowed bool, retryAfter int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now().Unix()
	l.ops++
	if l.ops%1024 == 0 {
		for k, b := range l.buckets {
			if now-b.start >= l.window {
				delete(l.buckets, k)
			}
		}
	}

	b, ok := l.buckets[key]
	if !ok || now-b.start >= l.window {
		b = &bucket{start: now}
		l.buckets[key] = b
	}
	b.count++
	if b.count > l.limit {
		remaining := l.window - (now - b.start)
		if remaining < 1 {
			remaining = 1
		}
		return false, int(remaining)
	}
	return true, 0
}
