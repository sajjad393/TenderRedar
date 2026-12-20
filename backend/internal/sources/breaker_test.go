package sources

import (
	"errors"
	"testing"
	"time"
)

func TestBreakerTripsAndRecovers(t *testing.T) {
	now := time.Now()
	b := NewBreaker(5, time.Minute)
	b.now = func() time.Time { return now }

	for i := 0; i < 4; i++ {
		b.Failure()
	}
	if state, _ := b.Status(); state != BreakerClosed {
		t.Fatalf("state = %s after 4 failures, want closed", state)
	}
	b.Failure() // 5th
	if state, failures := b.Status(); state != BreakerOpen || failures != 5 {
		t.Fatalf("state = %s / %d, want open / 5", state, failures)
	}
	if err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("Allow() = %v, want ErrCircuitOpen", err)
	}

	// Cool-off elapses: exactly one probe is let through
	now = now.Add(90 * time.Second)
	if err := b.Allow(); err != nil {
		t.Fatalf("half-open probe refused: %v", err)
	}
	if err := b.Allow(); !errors.Is(err, ErrCircuitOpen) {
		t.Fatal("second probe allowed while half-open")
	}

	// Probe fails -> back to open
	b.Failure()
	if state, _ := b.Status(); state != BreakerOpen {
		t.Fatalf("state = %s, want open after failed probe", state)
	}

	// Probe succeeds -> closed
	now = now.Add(90 * time.Second)
	_ = b.Allow()
	b.Success()
	if state, failures := b.Status(); state != BreakerClosed || failures != 0 {
		t.Fatalf("state = %s / %d, want closed / 0", state, failures)
	}
}

func TestRateLimiterRefills(t *testing.T) {
	now := time.Now()
	rl := NewRateLimiter()
	rl.now = func() time.Time { return now }

	ctx := t.Context()
	// burst 2 at 60/min: two immediate, third must wait for a token
	if err := rl.Wait(ctx, "epms.ppra.gov.pk", 60, 2); err != nil {
		t.Fatal(err)
	}
	if err := rl.Wait(ctx, "epms.ppra.gov.pk", 60, 2); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- rl.Wait(ctx, "epms.ppra.gov.pk", 60, 2) }()

	select {
	case err := <-done:
		t.Fatalf("third request did not wait (err=%v)", err)
	case <-time.After(80 * time.Millisecond):
	}
	now = now.Add(2 * time.Second) // one refill interval
	if err := <-done; err != nil {
		t.Fatalf("wait after refill: %v", err)
	}
}

func TestRateLimiterHonoursContext(t *testing.T) {
	rl := NewRateLimiter()
	if err := rl.Wait(t.Context(), "host", 1, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := contextWithTimeout(150 * time.Millisecond)
	defer cancel()
	if err := rl.Wait(ctx, "host", 1, 1); err == nil {
		t.Fatal("expected context cancellation while waiting for a token")
	}
}
