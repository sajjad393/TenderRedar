package ratelimit

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestRedisStore exercises the Lua script against a real server: INCR, the
// "set the TTL only on the first hit" rule, and the shared key namespace.
// Skipped when REDIS_URL is absent, so `go test ./...` still works on a
// machine without Redis.
func TestRedisStore(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:6379/0"
	}
	ctx := context.Background()
	rl, err := Dial(ctx, url)
	if err != nil {
		t.Skipf("no redis at %s: %v", url, err)
	}
	key := "test:" + time.Now().Format("150405.000000000")
	t.Cleanup(func() { _ = rl.Reset(ctx, key) })

	for i := 1; i <= 3; i++ {
		d, err := rl.Take(ctx, key, 3, time.Minute)
		if err != nil {
			t.Fatalf("take %d: %v", i, err)
		}
		if !d.Allowed || d.Remaining != 3-i {
			t.Fatalf("take %d = %+v", i, d)
		}
	}

	d, _ := rl.Take(ctx, key, 3, time.Minute)
	if d.Allowed {
		t.Fatal("4th take allowed by redis store")
	}
	if d.RetryAfter <= 0 || d.RetryAfter > time.Minute {
		t.Fatalf("retry_after = %v", d.RetryAfter)
	}

	// The TTL must be set once, not refreshed on every hit: a sliding expiry
	// would let a persistent caller sit in the same window forever.
	if ttl := rl.client.TTL(ctx, "tr:rl:"+key).Val(); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("ttl = %v", ttl)
	}

	// A short window really does roll over.
	short := key + ":short"
	t.Cleanup(func() { _ = rl.Reset(ctx, short) })
	if d, _ := rl.Take(ctx, short, 1, 300*time.Millisecond); !d.Allowed {
		t.Fatal("first short-window take refused")
	}
	if d, _ := rl.Take(ctx, short, 1, 300*time.Millisecond); d.Allowed {
		t.Fatal("second take inside the window allowed")
	}
	time.Sleep(400 * time.Millisecond)
	if d, _ := rl.Take(ctx, short, 1, 300*time.Millisecond); !d.Allowed {
		t.Fatalf("take after the window refused: %+v", d)
	}
}

// TestDialRejectsGarbage keeps a typo in REDIS_URL a startup error.
func TestDialRejectsGarbage(t *testing.T) {
	if _, err := Dial(context.Background(), "not-a-url"); err == nil {
		t.Fatal("Dial accepted a non-URL")
	}
}
