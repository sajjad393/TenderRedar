package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// takeScript is INCR + "start the clock on the first hit", atomically. PEXPIRE
// is only set when the counter is created, so the window is fixed from the
// first request rather than sliding forward under load.
const takeScript = `
local n = redis.call('INCR', KEYS[1])
if n == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
local ttl = redis.call('PTTL', KEYS[1])
return {n, ttl}
`

// Redis is the shared store: every API replica counts into the same keys, so a
// client cannot multiply its budget by hitting a different instance.
type Redis struct {
	client redis.UniversalClient
	script *redis.Script
}

// NewRedis wraps an existing client. The caller owns its lifecycle.
func NewRedis(client redis.UniversalClient) *Redis {
	return &Redis{client: client, script: redis.NewScript(takeScript)}
}

// Dial connects to REDIS_URL and proves the connection before returning, so a
// misconfigured URL is a startup error rather than a stream of fail-open
// warnings later.
func Dial(ctx context.Context, url string) (*Redis, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	client := redis.NewClient(opts)
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return NewRedis(client), nil
}

// Take implements Store. The key is namespaced under tr:rl: so the limiter can
// share a Redis instance with the worker's queues without colliding.
func (r *Redis) Take(ctx context.Context, key string, limit int, window time.Duration) (Decision, error) {
	res, err := r.script.Run(ctx, r.client, []string{"tr:rl:" + key},
		window.Milliseconds()).Slice()
	if err != nil {
		return Decision{}, err
	}
	count, _ := res[0].(int64)
	ttl, _ := res[1].(int64)

	d := Decision{Limit: limit, Allowed: count <= int64(limit)}
	if d.Allowed {
		d.Remaining = limit - int(count)
	}
	if ttl > 0 {
		d.RetryAfter = time.Duration(ttl) * time.Millisecond
	} else {
		d.RetryAfter = window
	}
	return d, nil
}

// Reset drops a key. Used by tests and by an operator unblocking a client.
func (r *Redis) Reset(ctx context.Context, key string) error {
	return r.client.Del(ctx, "tr:rl:"+key).Err()
}
