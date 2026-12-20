// Command loadtest drives a fixed request rate at one endpoint and reports the
// latency distribution.
//
// It exists because k6 is the right tool for CI but not always available where
// the numbers are actually needed (a laptop, a single-host deploy, this repo's
// own verification): `tests/load/tenders.js` is the canonical k6 script, and
// this is the same measurement with nothing to install. Both use an *open* loop —
// requests are scheduled at a fixed rate regardless of how fast the server
// answers — because a closed loop of N workers quietly lowers the rate when the
// server slows down, which is exactly when you want the rate held.
//
//	go run ./cmd/loadtest -url http://127.0.0.1:8080/api/v1/tenders -rps 50 -duration 30s
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type result struct {
	latencies []time.Duration
	errors    int64
	statuses  map[int]int64
	bytes     int64
}

func main() {
	var (
		target   = flag.String("url", "http://127.0.0.1:8080/api/v1/tenders", "URL to hammer")
		rps      = flag.Int("rps", 50, "requests per second (open loop)")
		duration = flag.Duration("duration", 30*time.Second, "how long to run")
		workers  = flag.Int("workers", 50, "concurrent requests in flight")
		p95Max   = flag.Duration("p95-max", 300*time.Millisecond, "fail when p95 exceeds this")
		maxErr   = flag.Float64("max-error-rate", 0.01, "fail when the share of error responses exceeds this")
		warmup   = flag.Duration("warmup", 3*time.Second, "requests sent before measuring")
		header   = flag.String("header", "", "extra header, e.g. 'X-Internal-Token: abc'")
		// jitter makes every request a different cache key. The default run
		// measures the coding of one hot URL; with -jitter it measures the query
		// path for a reader who filtered something, which is the honest number
		// for "can it serve 50 different page views a second".
		jitter = flag.Bool("jitter", false, "append a random parameter so no two requests share a cache key")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        *workers * 2,
			MaxIdleConnsPerHost: *workers * 2,
			IdleConnTimeout:     90 * time.Second,
		},
	}

	res := &result{statuses: map[int]int64{}}
	var mu sync.Mutex
	sem := make(chan struct{}, *workers)
	var issued int64

	do := func() {
		sem <- struct{}{}
		defer func() { <-sem }()

		url := *target
		if *jitter {
			sep := "?"
			for i := 0; i < len(url); i++ {
				if url[i] == '?' {
					sep = "&"
					break
				}
			}
			url += sep + "_lt=" + strconv.FormatInt(rand.Int63(), 36)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			atomic.AddInt64(&res.errors, 1)
			return
		}
		if *header != "" {
			if k, v, ok := splitHeader(*header); ok {
				req.Header.Set(k, v)
			}
		}
		start := time.Now()
		resp, err := client.Do(req)
		elapsed := time.Since(start)
		if err != nil {
			atomic.AddInt64(&res.errors, 1)
			return
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		mu.Lock()
		res.latencies = append(res.latencies, elapsed)
		res.statuses[resp.StatusCode]++
		res.bytes += n
		mu.Unlock()
		// Anything that is not a 2xx or a 304 is an error here. Counting only
		// 5xx let a run where every request was rate-limited report "p95 1 ms,
		// PASS" — the fastest possible way to be wrong.
		if resp.StatusCode >= 400 {
			atomic.AddInt64(&res.errors, 1)
		}
	}

	// Warm-up: TLS handshakes and connection setup belong to the first second,
	// not to the measurement.
	fmt.Printf("warming up for %s…\n", *warmup)
	warmUntil := time.Now().Add(*warmup)
	for time.Now().Before(warmUntil) {
		do()
	}
	mu.Lock()
	res.latencies = nil
	res.bytes = 0
	res.statuses = map[int]int64{}
	mu.Unlock()
	atomic.StoreInt64(&res.errors, 0)

	fmt.Printf("running %d rps for %s against %s\n", *rps, *duration, *target)
	interval := time.Second / time.Duration(*rps)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.Now().Add(*duration)

	for {
		select {
		case <-ctx.Done():
			goto done
		case <-ticker.C:
			if time.Now().After(deadline) {
				goto done
			}
			atomic.AddInt64(&issued, 1)
			go do()
		}
	}
done:
	// Let in-flight requests finish so their latencies are counted.
	for i := 0; i < *workers; i++ {
		sem <- struct{}{}
	}
	report(res, *p95Max, *maxErr, *duration, *rps)
}

func splitHeader(h string) (string, string, bool) {
	for i := 0; i < len(h); i++ {
		if h[i] == ':' {
			return h[:i], trimSpace(h[i+1:]), true
		}
	}
	return "", "", false
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

func report(res *result, p95Max time.Duration, maxErr float64, duration time.Duration, rps int) {
	if len(res.latencies) == 0 {
		fmt.Println("no successful responses — nothing measured")
		os.Exit(1)
	}
	sort.Slice(res.latencies, func(i, j int) bool { return res.latencies[i] < res.latencies[j] })
	pct := func(p float64) time.Duration {
		if len(res.latencies) == 0 {
			return 0
		}
		idx := int(float64(len(res.latencies)-1) * p)
		return res.latencies[idx]
	}

	total := len(res.latencies)
	achieved := float64(total) / duration.Seconds()
	fmt.Printf("\n  requests   %d (%d requested, %.1f rps achieved)\n", total, rps*int(duration.Seconds()), achieved)
	fmt.Printf("  errors     %d\n", res.errors)
	fmt.Printf("  statuses   %v\n", res.statuses)
	fmt.Printf("  p50        %s\n", pct(0.50).Round(time.Millisecond))
	fmt.Printf("  p90        %s\n", pct(0.90).Round(time.Millisecond))
	fmt.Printf("  p95        %s   (budget %s)\n", pct(0.95).Round(time.Millisecond), p95Max)
	fmt.Printf("  p99        %s\n", pct(0.99).Round(time.Millisecond))
	fmt.Printf("  slowest    %s\n", res.latencies[total-1].Round(time.Millisecond))

	if p95 := pct(0.95); p95 > p95Max {
		fmt.Printf("\nFAIL p95 %s exceeds the %s budget\n", p95.Round(time.Millisecond), p95Max)
		os.Exit(1)
	}
	if rate := float64(res.errors) / float64(total); rate > maxErr {
		fmt.Printf("\nFAIL error rate %.2f%% is above %.2f%% (%v)\n",
			100*rate, 100*maxErr, res.statuses)
		os.Exit(1)
	}
	fmt.Printf("\nPASS p95 %s ≤ %s at %d rps\n", pct(0.95).Round(time.Millisecond), p95Max, rps)
}
