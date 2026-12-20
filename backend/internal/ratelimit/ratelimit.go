// Package ratelimit puts a cost on repeated requests: a per-client fixed
// window, counted in Redis so every API replica shares one budget.
//
// Two deliberate choices:
//
//   - Fixed window, not token bucket. A caller that hammers the boundary can
//     burst up to 2x the limit; that is fine for a read-only public catalogue
//     and costs one INCR per request instead of a sorted set.
//   - Fail open. If Redis is unreachable the request is served and the failure
//     is logged. Losing the limiter must never take the site down with it — the
//     CDN in front is the first line of defence, this is the second.
package ratelimit

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/tenderradar/backend/internal/obs"
)

// Decision is what one Take() established.
type Decision struct {
	Allowed    bool
	Limit      int
	Remaining  int
	RetryAfter time.Duration
}

// Store counts hits. Implementations must be safe for concurrent use.
type Store interface {
	// Take records one hit for key and reports the state of the window.
	Take(ctx context.Context, key string, limit int, window time.Duration) (Decision, error)
}

// Limiter turns a Store into HTTP middleware.
type Limiter struct {
	store  Store
	log    *slog.Logger
	window time.Duration
}

// New builds a limiter over window. A nil store means "no limiting": every
// request is allowed, which is what a bare development run should do.
func New(store Store, window time.Duration, log *slog.Logger) *Limiter {
	if window <= 0 {
		window = time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	return &Limiter{store: store, log: log, window: window}
}

// Enabled reports whether requests are actually being counted.
func (l *Limiter) Enabled() bool { return l != nil && l.store != nil }

// Tier is one named budget, e.g. "public" or "auth".
type Tier struct {
	Name  string
	Limit int // requests per window
}

// Middleware applies a tier. The client is identified by API key when one is
// presented, otherwise by address; a shared CDN address would otherwise put
// every visitor in one bucket, so trusted-proxy mode reads X-Forwarded-For.
func (l *Limiter) Middleware(t Tier, trustForwarded bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if !l.Enabled() || t.Limit <= 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := t.Name + ":" + ClientKey(r, trustForwarded)
			d, err := l.store.Take(r.Context(), key, t.Limit, l.window)
			if err != nil {
				// Fail open, loudly.
				l.log.Warn("rate limiter unavailable, request allowed",
					"tier", t.Name, "err", err, "request_id", obs.RequestIDFrom(r.Context()))
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(d.Limit))
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(d.Remaining))
			w.Header().Set("X-RateLimit-Policy", t.Name)
			if d.Allowed {
				next.ServeHTTP(w, r)
				return
			}
			obs.RateLimited.WithLabelValues(t.Name).Inc()
			retry := int(d.RetryAfter.Seconds())
			if retry < 1 {
				retry = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limited","retry_after":` + strconv.Itoa(retry) + `}`))
		})
	}
}

// ClientKey identifies the caller. The API key wins because a key is a
// person; an address is often a whole office behind one NAT.
func ClientKey(r *http.Request, trustForwarded bool) string {
	if k := r.Header.Get("X-API-Key"); k != "" {
		return "key:" + k
	}
	if trustForwarded {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			// First hop is the client; the rest are proxies it passed through.
			for i := 0; i < len(xff); i++ {
				if xff[i] == ',' {
					return "ip:" + trim(xff[:i])
				}
			}
			return "ip:" + trim(xff)
		}
		if rip := r.Header.Get("X-Real-IP"); rip != "" {
			return "ip:" + trim(rip)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return "ip:" + host
	}
	return "ip:" + r.RemoteAddr
}

func trim(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

// Memory is a Store for tests and for a single-process development run: the
// budget is per process, so two replicas would each allow the full limit. It
// exists so the middleware can be exercised without a Redis server.
type Memory struct {
	mu   sync.Mutex
	now  func() time.Time
	hits map[string]*bucket
}

type bucket struct {
	count   int
	expires time.Time
}

// NewMemory returns an in-process store. now may be nil (wall clock).
func NewMemory(now func() time.Time) *Memory {
	if now == nil {
		now = time.Now
	}
	return &Memory{now: now, hits: make(map[string]*bucket)}
}

// Take implements Store.
func (m *Memory) Take(_ context.Context, key string, limit int, window time.Duration) (Decision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	b, ok := m.hits[key]
	if !ok || now.After(b.expires) {
		// Sweep a few expired windows when the map grows; a long-running dev
		// process should not leak one entry per visitor forever.
		if len(m.hits) > 4096 {
			for k, v := range m.hits {
				if now.After(v.expires) {
					delete(m.hits, k)
				}
			}
		}
		b = &bucket{expires: now.Add(window)}
		m.hits[key] = b
	}
	b.count++

	d := Decision{Limit: limit, Allowed: b.count <= limit}
	if d.Allowed {
		d.Remaining = limit - b.count
	} else {
		d.RetryAfter = b.expires.Sub(now)
	}
	return d, nil
}
