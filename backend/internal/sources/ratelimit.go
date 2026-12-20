package sources

import (
	"context"
	"sync"
	"time"
)

// RateLimiter is a per-host token bucket. The spec's defaults (10 req/min,
// burst 2) exist because these are government portals that fall over under
// load — being slower is the correct trade.
type RateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	now     func() time.Time
}

type bucket struct {
	tokens   float64
	lastFill time.Time
}

// NewRateLimiter creates an empty limiter (one bucket per host, lazily).
func NewRateLimiter() *RateLimiter {
	return &RateLimiter{buckets: map[string]*bucket{}, now: time.Now}
}

// Wait blocks until a token is available for host or the context is cancelled.
func (l *RateLimiter) Wait(ctx context.Context, host string, perMinute, burst int) error {
	if perMinute <= 0 {
		perMinute = 60
	}
	if burst <= 0 {
		burst = 1
	}
	refillPerSec := float64(perMinute) / 60.0

	for {
		l.mu.Lock()
		b, ok := l.buckets[host]
		if !ok {
			b = &bucket{tokens: float64(burst), lastFill: l.now()}
			l.buckets[host] = b
		}
		now := l.now()
		elapsed := now.Sub(b.lastFill).Seconds()
		if elapsed > 0 {
			b.tokens = min(float64(burst), b.tokens+elapsed*refillPerSec)
			b.lastFill = now
		}

		if b.tokens >= 1 {
			b.tokens--
			l.mu.Unlock()
			return nil
		}

		// Time until the next token, capped so a cancelled context is noticed.
		waitSecs := (1 - b.tokens) / refillPerSec
		l.mu.Unlock()

		wait := time.Duration(waitSecs * float64(time.Second))
		if wait > time.Second {
			wait = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}
