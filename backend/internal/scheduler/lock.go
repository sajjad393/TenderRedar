// Package scheduler holds the parts of a worker pass that are easy to get
// wrong: who is allowed to run a source right now, what a crashed run leaves
// behind, what happens to a source that has failed too often, and what a
// deadline that has passed means for a published notice.
//
// The worker itself stays thin: it asks this package what to do, then does it.
package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Lease is a held lock. Release is idempotent; releasing a lease that has
// already expired and been taken by another worker does nothing at all.
type Lease interface {
	Renew(ctx context.Context) error
	Release(ctx context.Context) error
}

// Locker hands out one lease per key across every worker process.
type Locker interface {
	// TryAcquire returns ok=false when another worker already holds the key.
	TryAcquire(ctx context.Context, key string, ttl time.Duration) (Lease, bool, error)
}

// releaseScript deletes the key only if we still own it. A plain DEL would let a
// slow worker whose lease had expired delete the *next* worker's lease.
const releaseScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`

// renewScript extends the TTL only while we still own the key, so a lease that
// was lost (worker paused past its TTL, another worker took over) is reported
// as lost rather than silently re-created.
const renewScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`

// RedisLocker is the real implementation: SET NX PX is atomic, and the TTL
// means a worker that dies without releasing cannot block a source forever.
type RedisLocker struct {
	client  redis.UniversalClient
	release *redis.Script
	renew   *redis.Script
	// token identifies this process's leases, so we never touch a peer's.
	token string
}

// NewRedisLocker wraps a client. Each worker instance gets its own token.
func NewRedisLocker(client redis.UniversalClient) *RedisLocker {
	buf := make([]byte, 12)
	_, _ = rand.Read(buf)
	return &RedisLocker{
		client:  client,
		release: redis.NewScript(releaseScript),
		renew:   redis.NewScript(renewScript),
		token:   hex.EncodeToString(buf),
	}
}

// TryAcquire implements Locker.
func (l *RedisLocker) TryAcquire(ctx context.Context, key string, ttl time.Duration) (Lease, bool, error) {
	ok, err := l.client.SetNX(ctx, "tr:lock:"+key, l.token, ttl).Result()
	if err != nil {
		return nil, false, fmt.Errorf("acquire %s: %w", key, err)
	}
	if !ok {
		return nil, false, nil
	}
	return &redisLease{locker: l, key: key, ttl: ttl}, true, nil
}

type redisLease struct {
	locker *RedisLocker
	key    string
	ttl    time.Duration
}

// Renew extends the lease, and tells the caller when it is no longer ours.
func (l *redisLease) Renew(ctx context.Context) error {
	n, err := l.locker.renew.Run(ctx, l.locker.client, []string{"tr:lock:" + l.key},
		l.locker.token, l.ttl.Milliseconds()).Int64()
	if err != nil {
		return fmt.Errorf("renew %s: %w", l.key, err)
	}
	if n == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Release implements Lease.
func (l *redisLease) Release(ctx context.Context) error {
	err := l.locker.release.Run(ctx, l.locker.client, []string{"tr:lock:" + l.key}, l.locker.token).Err()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("release %s: %w", l.key, err)
	}
	return nil
}

// ErrLeaseLost means the lease expired (or was taken) while work was running.
var ErrLeaseLost = errors.New("lease no longer held")

// MemoryLocker is for a single-process development run (and for tests): it
// enforces the same lease semantics but only within this process, so two
// workers would still collide. It exists so the worker can run without Redis.
type MemoryLocker struct {
	mu      sync.Mutex
	now     func() time.Time
	holders map[string]memoryHolder
}

type memoryHolder struct {
	token  string
	expiry time.Time
}

// NewMemoryLocker returns a clock-injectable in-process locker.
func NewMemoryLocker(now func() time.Time) *MemoryLocker {
	if now == nil {
		now = time.Now
	}
	return &MemoryLocker{now: now, holders: map[string]memoryHolder{}}
}

// TryAcquire implements Locker.
func (m *MemoryLocker) TryAcquire(_ context.Context, key string, ttl time.Duration) (Lease, bool, error) {
	if ttl <= 0 {
		ttl = time.Minute
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, held := m.holders[key]; held && m.now().Before(h.expiry) {
		return nil, false, nil
	}
	token := fmt.Sprintf("%d", m.now().UnixNano())
	m.holders[key] = memoryHolder{token: token, expiry: m.now().Add(ttl)}
	expiry := m.now().Add(ttl)
	return &memoryLease{l: m, key: key, token: token, ttl: ttl, expiry: expiry}, true, nil
}

type memoryLease struct {
	l      *MemoryLocker
	key    string
	token  string
	ttl    time.Duration
	expiry time.Time
}

func (l *memoryLease) Renew(context.Context) error {
	l.l.mu.Lock()
	defer l.l.mu.Unlock()
	h, held := l.l.holders[l.key]
	if !held || h.token != l.token || !l.l.now().Before(h.expiry) {
		return ErrLeaseLost
	}
	l.l.holders[l.key] = memoryHolder{token: l.token, expiry: l.l.now().Add(l.ttl)}
	return nil
}

func (l *memoryLease) Release(context.Context) error {
	l.l.mu.Lock()
	defer l.l.mu.Unlock()
	if h, held := l.l.holders[l.key]; held && h.token == l.token {
		delete(l.l.holders, l.key)
	}
	return nil
}

// KeepAlive renews a lease in the background until the returned stop function
// is called or the lease is lost. It exists because a sync can outlive its TTL:
// without renewal a slow source would be double-run by the next worker, and
// without noticing the loss the slow worker would keep writing as if it were
// still the only one.
func KeepAlive(ctx context.Context, lease Lease, ttl time.Duration, onLost func(error)) (stop func()) {
	interval := ttl / 3
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if err := lease.Renew(ctx); err != nil {
					if onLost != nil {
						onLost(err)
					}
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}
