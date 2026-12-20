package sources

import (
	"errors"
	"sync"
	"time"
)

// ErrCircuitOpen is returned while a source's breaker is tripped.
var ErrCircuitOpen = errors.New("sources: circuit breaker open")

// BreakerState is exported for the admin dashboard.
type BreakerState string

const (
	BreakerClosed   BreakerState = "closed"
	BreakerOpen     BreakerState = "open"
	BreakerHalfOpen BreakerState = "half_open"
)

// Breaker stops us hammering a portal that is down. The spec's rule is five
// consecutive failures; the breaker then blocks for a cool-off, lets a single
// probe through, and closes again on success.
type Breaker struct {
	mu        sync.Mutex
	threshold int
	coolOff   time.Duration
	failures  int
	openedAt  time.Time
	state     BreakerState
	now       func() time.Time
}

// NewBreaker returns a breaker that trips after `threshold` consecutive
// failures and stays open for `coolOff`.
func NewBreaker(threshold int, coolOff time.Duration) *Breaker {
	if threshold <= 0 {
		threshold = 5
	}
	if coolOff <= 0 {
		coolOff = 15 * time.Minute
	}
	return &Breaker{threshold: threshold, coolOff: coolOff, state: BreakerClosed, now: time.Now}
}

// Allow reports whether a request may proceed, transitioning open→half-open
// once the cool-off has elapsed.
func (b *Breaker) Allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case BreakerClosed:
		return nil
	case BreakerOpen:
		if b.now().Sub(b.openedAt) >= b.coolOff {
			b.state = BreakerHalfOpen
			return nil // let exactly one probe through
		}
		return ErrCircuitOpen
	case BreakerHalfOpen:
		return ErrCircuitOpen // probe already in flight
	}
	return nil
}

// Success records a good request.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.state = BreakerClosed
}

// Failure records a bad request and trips the breaker if warranted.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	if b.failures >= b.threshold && b.state != BreakerOpen {
		b.state = BreakerOpen
		b.openedAt = b.now()
	}
	if b.state == BreakerHalfOpen {
		b.state = BreakerOpen
		b.openedAt = b.now()
	}
}

// Status returns the current state and failure count.
func (b *Breaker) Status() (BreakerState, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state, b.failures
}
