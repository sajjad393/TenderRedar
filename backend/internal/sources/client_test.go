package sources

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testClient returns a client wired to a private httptest server. The SSRF
// guard is relaxed only for loopback, which is exactly what tests use.
func testClient(t *testing.T, p Policy) *Client {
	t.Helper()
	if p.Code == "" {
		p = DefaultPolicy("test")
	}
	p.RateLimitRPM = 6000 // no waiting in tests unless a test asks for it
	p.Burst = 100
	c := NewClient(p, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.guard.AllowPrivate = true
	return c
}

func TestFetchSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		if got := r.Header.Get("User-Agent"); !strings.Contains(got, "TenderRadarBot") {
			t.Errorf("user agent = %q, expected an honest TenderRadarBot string", got)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html>tenders</html>")
	}))
	defer srv.Close()

	resp, err := testClient(t, Policy{}).Get(context.Background(), srv.URL+"/tenders")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if resp.Status != 200 || string(resp.Body) != "<html>tenders</html>" {
		t.Fatalf("resp = %+v", resp)
	}
	if resp.ContentType != "text/html" {
		t.Fatalf("content type = %q, want normalised text/html", resp.ContentType)
	}
}

func TestRetriesOn5xxThenSucceeds(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		if atomic.AddInt32(&hits, 1) < 3 {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	c := testClient(t, Policy{})
	resp, err := c.Get(context.Background(), srv.URL+"/x")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if resp.Attempts != 3 {
		t.Fatalf("attempts = %d, want 3", resp.Attempts)
	}
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Fatalf("server hits = %d, want 3", got)
	}
}

func TestNoRetryOnDefinitiveAnswers(t *testing.T) {
	for _, status := range []int{404, 403, 401, 400} {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/robots.txt" {
				w.WriteHeader(404)
				return
			}
			atomic.AddInt32(&hits, 1)
			w.WriteHeader(status)
		}))

		c := testClient(t, Policy{})
		_, err := c.Get(context.Background(), srv.URL+"/x")
		if err == nil {
			t.Errorf("status %d: expected an error", status)
		}
		if got := atomic.LoadInt32(&hits); got != 1 {
			t.Errorf("status %d: server hit %d times, want exactly 1 (no retry)", status, got)
		}
		srv.Close()
	}
}

func TestSizeCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Write(make([]byte, 2048))
	}))
	defer srv.Close()

	p := DefaultPolicy("test")
	p.MaxBytes = 1024
	c := testClient(t, p)
	if _, err := c.Get(context.Background(), srv.URL+"/big.pdf"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestContentTypeAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte("not a tender"))
	}))
	defer srv.Close()

	if _, err := testClient(t, Policy{}).Get(context.Background(), srv.URL+"/x"); !errors.Is(err, ErrBadContentType) {
		t.Fatalf("err = %v, want ErrBadContentType", err)
	}
}

func TestRobotsDisallowPreventsTheRequest(t *testing.T) {
	var listingHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			fmt.Fprint(w, "User-agent: tenderradarbot\nDisallow: /opportunities/\n")
		default:
			atomic.AddInt32(&listingHits, 1)
			fmt.Fprint(w, "<html/>")
		}
	}))
	defer srv.Close()

	c := testClient(t, Policy{})
	_, err := c.Get(context.Background(), srv.URL+"/opportunities/federal/1")
	if !errors.Is(err, ErrRobotsDisallowed) {
		t.Fatalf("err = %v, want ErrRobotsDisallowed", err)
	}
	if got := atomic.LoadInt32(&listingHits); got != 0 {
		t.Fatalf("disallowed URL was fetched %d times — the robots gate must run first", got)
	}

	// A path outside the disallow rule still works.
	if _, err := c.Get(context.Background(), srv.URL+"/public/list"); err != nil {
		t.Fatalf("allowed path failed: %v", err)
	}
}

func TestCircuitBreakerOpensAfterFiveFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(500)
	}))
	defer srv.Close()

	p := DefaultPolicy("test")
	p.RetryAttempts = 1 // one attempt per call, so 5 calls == 5 failures
	c := testClient(t, p)

	for i := 0; i < 5; i++ {
		if _, err := c.Get(context.Background(), srv.URL+"/x"); err == nil {
			t.Fatalf("call %d: expected failure", i+1)
		}
	}
	if state, failures := c.Breaker(); state != BreakerOpen || failures < 5 {
		t.Fatalf("breaker = %s / %d, want open / >=5", state, failures)
	}
	if _, err := c.Get(context.Background(), srv.URL+"/x"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("err = %v, want ErrCircuitOpen — we must stop hammering a dead portal", err)
	}
}

func TestGuardBlocksPrivateAddressesInClient(t *testing.T) {
	c := NewClient(DefaultPolicy("test"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	// AllowPrivate deliberately left false here.
	if _, err := c.Get(context.Background(), "http://127.0.0.1:9/secret"); !errors.Is(err, ErrBlockedURL) {
		t.Fatalf("err = %v, want ErrBlockedURL", err)
	}
	if _, err := c.Get(context.Background(), "http://169.254.169.254/latest/meta-data/"); !errors.Is(err, ErrBlockedURL) {
		t.Fatalf("metadata endpoint not blocked: %v", err)
	}
}

func TestContextCancellationWhileRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	p := DefaultPolicy("test")
	p.RateLimitRPM = 1 // one request a minute
	p.Burst = 1
	c := testClient(t, p)
	c.policy.RateLimitRPM, c.policy.Burst = 1, 1

	if _, err := c.Get(context.Background(), srv.URL+"/1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := c.Get(ctx, srv.URL+"/2"); err == nil {
		t.Fatal("expected the rate limiter to block until the context expired")
	}
}

func TestDecompressesGzipBodies(t *testing.T) {
	page := strings.Repeat("<html>tender</html>", 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		defer zw.Close()
		zw.Write([]byte(page))
	}))
	defer srv.Close()

	resp, err := testClient(t, Policy{}).Get(context.Background(), srv.URL+"/x")
	if err != nil {
		t.Fatalf("gzip body: %v", err)
	}
	if string(resp.Body) != page {
		t.Fatalf("body was not decompressed (len %d, want %d)", len(resp.Body), len(page))
	}
}

func TestGzipBombIsCappedAfterDecompression(t *testing.T) {
	// 4 MiB of zeros compresses to a few KB; the cap must count decompressed
	// bytes, otherwise one hostile page could exhaust worker memory.
	payload := make([]byte, 4<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		defer zw.Close()
		zw.Write(payload)
	}))
	defer srv.Close()

	p := DefaultPolicy("test")
	p.MaxBytes = 64 << 10
	if _, err := testClient(t, p).Get(context.Background(), srv.URL+"/bomb"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge on the decompressed size", err)
	}
}
