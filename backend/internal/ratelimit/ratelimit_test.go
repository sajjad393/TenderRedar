package ratelimit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestMemoryStoreCountsWithinOneWindow is the behaviour the middleware depends
// on: limit N allows N, the (N+1)th is refused, and the window resets.
func TestMemoryStoreCountsWithinOneWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := NewMemory(func() time.Time { return now })
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		d, err := store.Take(ctx, "k", 3, time.Minute)
		if err != nil {
			t.Fatalf("take %d: %v", i, err)
		}
		if !d.Allowed {
			t.Fatalf("take %d refused, want allowed", i)
		}
		if want := 3 - i; d.Remaining != want {
			t.Fatalf("take %d remaining = %d, want %d", i, d.Remaining, want)
		}
	}

	d, _ := store.Take(ctx, "k", 3, time.Minute)
	if d.Allowed {
		t.Fatal("4th take allowed, want refused")
	}
	if d.RetryAfter <= 0 || d.RetryAfter > time.Minute {
		t.Fatalf("retry_after = %v, want inside the window", d.RetryAfter)
	}

	// A different key has its own budget.
	if d, _ := store.Take(ctx, "other", 3, time.Minute); !d.Allowed || d.Remaining != 2 {
		t.Fatalf("separate key: %+v", d)
	}

	// One minute later the window has rolled over.
	now = now.Add(time.Minute + time.Second)
	if d, _ := store.Take(ctx, "k", 3, time.Minute); !d.Allowed || d.Remaining != 2 {
		t.Fatalf("after window: %+v", d)
	}
}

// TestMiddlewareRefusesWithHeaders pins the contract a client sees on 429.
func TestMiddlewareRefusesWithHeaders(t *testing.T) {
	h := New(NewMemory(nil), time.Minute, quietLog()).
		Middleware(Tier{Name: "public", Limit: 2}, false)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))

	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders", nil)
		req.RemoteAddr = "203.0.113.9:5555"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	first, second, third := call(), call(), call()
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("first two = %d, %d, want 200", first.Code, second.Code)
	}
	if got := first.Header().Get("X-RateLimit-Limit"); got != "2" {
		t.Fatalf("limit header = %q", got)
	}
	if got := second.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Fatalf("remaining after 2nd = %q, want 0", got)
	}

	if third.Code != http.StatusTooManyRequests {
		t.Fatalf("third = %d, want 429", third.Code)
	}
	if third.Header().Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
	if third.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("a 429 must not be cached")
	}
	var body struct {
		Error      string `json:"error"`
		RetryAfter int    `json:"retry_after"`
	}
	if err := json.Unmarshal(third.Body.Bytes(), &body); err != nil {
		t.Fatalf("429 body not JSON: %v (%q)", err, third.Body.String())
	}
	if body.Error != "rate_limited" || body.RetryAfter < 1 {
		t.Fatalf("429 body = %+v", body)
	}
}

// TestMiddlewareFailsOpen keeps the site up when Redis dies: a limiter error
// must never become a 5xx for a visitor.
func TestMiddlewareFailsOpen(t *testing.T) {
	h := New(brokenStore{}, time.Minute, quietLog()).
		Middleware(Tier{Name: "public", Limit: 1}, false)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("still here"))
		}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tenders", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "still here" {
		t.Fatalf("broken store = %d %q, want the request served", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-RateLimit-Limit") != "" {
		t.Fatal("no rate-limit headers should be claimed when the count is unknown")
	}
}

type brokenStore struct{}

func (brokenStore) Take(context.Context, string, int, time.Duration) (Decision, error) {
	return Decision{}, errors.New("redis: connection refused")
}

// TestNilLimiterDoesNotLimit is the development default.
func TestNilLimiterDoesNotLimit(t *testing.T) {
	var l *Limiter
	h := l.Middleware(Tier{Name: "public", Limit: 1}, false)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d with no limiter", i, rec.Code)
		}
	}
}

// TestClientKey covers the two identities and the proxy rule: an untrusted
// X-Forwarded-For must be ignored, because otherwise any caller could choose a
// new bucket per request.
func TestClientKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "198.51.100.7:4444"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 10.0.0.1")

	if got := ClientKey(req, false); got != "ip:198.51.100.7" {
		t.Fatalf("untrusted proxy: %q", got)
	}
	if got := ClientKey(req, true); got != "ip:1.2.3.4" {
		t.Fatalf("trusted proxy: %q", got)
	}

	req.Header.Set("X-API-Key", "abc123")
	if got := ClientKey(req, true); got != "key:abc123" {
		t.Fatalf("api key should win: %q", got)
	}
}
