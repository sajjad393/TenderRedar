package sources

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	// ErrRobotsDisallowed is returned when robots.txt forbids the path.
	ErrRobotsDisallowed = errors.New("sources: disallowed by robots.txt")
	// ErrTooLarge is returned when a response exceeds the size cap.
	ErrTooLarge = errors.New("sources: response exceeds size limit")
	// ErrBadContentType is returned for types we refuse to process.
	ErrBadContentType = errors.New("sources: unexpected content type")
)

// Policy is the per-source configuration the client enforces. It mirrors the
// tender_sources row, so "what the crawler does" and "what the DB says" cannot
// drift apart.
type Policy struct {
	Code             string
	UserAgent        string
	RateLimitRPM     int
	Burst            int
	MaxBytes         int64
	Timeout          time.Duration
	AllowedTypes     []string
	CircuitThreshold int
	CoolOff          time.Duration
	RobotsTTL        time.Duration
	// RetryAttempts is total attempts (1 = no retry).
	RetryAttempts int
}

// DefaultPolicy returns the spec's defaults (10 rpm, burst 2, 45s).
func DefaultPolicy(code string) Policy {
	return Policy{
		Code:             code,
		UserAgent:        "TenderRadarBot/1.0 (+https://tenderradar.pk/bot)",
		RateLimitRPM:     10,
		Burst:            2,
		MaxBytes:         25 << 20, // 25 MiB
		Timeout:          45 * time.Second,
		AllowedTypes:     []string{"text/html", "application/xhtml+xml", "application/json", "application/pdf", "text/plain"},
		CircuitThreshold: 5,
		CoolOff:          15 * time.Minute,
		RobotsTTL:        24 * time.Hour,
		RetryAttempts:    3,
	}
}

// Response is a successful fetch.
type Response struct {
	URL         string
	Status      int
	ContentType string
	Body        []byte
	FetchedAt   time.Time
	Attempts    int
}

// Client is the only way a connector may make an HTTP request.
type Client struct {
	policy  Policy
	http    *http.Client
	guard   *Guard
	limiter *RateLimiter
	breaker *Breaker
	log     *slog.Logger

	robotsMu  sync.RWMutex
	robots    *Robots
	robotsErr error
	robotsAt  time.Time
}

// NewClient wires the full stack: SSRF guard → redirect guard → rate limit →
// circuit breaker → robots gate → retry/backoff → size cap.
func NewClient(policy Policy, logger *slog.Logger) *Client {
	if policy.UserAgent == "" {
		policy.UserAgent = DefaultPolicy(policy.Code).UserAgent
	}
	guard := NewGuard()
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          50,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Client{
		policy:  policy,
		guard:   guard,
		limiter: NewRateLimiter(),
		breaker: NewBreaker(policy.CircuitThreshold, policy.CoolOff),
		log:     logger,
		http: &http.Client{
			Timeout:       policy.Timeout,
			Transport:     transport,
			CheckRedirect: guard.CheckRedirect,
		},
	}
}

// Breaker exposes state for the admin dashboard.
func (c *Client) Breaker() (BreakerState, int) { return c.breaker.Status() }

// Get fetches a URL under the full policy. It retries transient failures and
// never retries a definitive answer (401/403/404).
func (c *Client) Get(ctx context.Context, rawURL string) (*Response, error) {
	u, _, err := c.guard.Resolve(ctx, rawURL)
	if err != nil {
		return nil, err
	}

	if err := c.ensureRobots(ctx, u); err != nil {
		return nil, err
	}
	if !c.robotsAllows(u) {
		return nil, fmt.Errorf("%w: %s%s", ErrRobotsDisallowed, u.Host, u.Path)
	}

	attempts := max(1, c.policy.RetryAttempts)
	var lastErr error

	for attempt := 1; attempt <= attempts; attempt++ {
		if err := c.breaker.Allow(); err != nil {
			return nil, err
		}
		if err := c.limiter.Wait(ctx, u.Host, c.policy.RateLimitRPM, c.policy.Burst); err != nil {
			return nil, err
		}

		resp, err := c.do(ctx, u)
		if err == nil {
			c.breaker.Success()
			resp.Attempts = attempt
			return resp, nil
		}

		lastErr = err
		if !isRetryable(err) {
			// A definitive answer is not a failure of the portal, but 5xx are.
			if isServerFailure(err) {
				c.breaker.Failure()
			}
			return nil, err
		}
		c.breaker.Failure()

		if attempt < attempts {
			backoff := time.Duration(1<<uint(attempt-1)) * time.Second
			jitter := time.Duration(rand.Int63n(int64(500 * time.Millisecond)))
			c.log.Warn("fetch retry",
				"source", c.policy.Code, "url", rawURL, "attempt", attempt,
				"backoff", (backoff + jitter).String(), "err", err.Error())
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff + jitter):
			}
		}
	}
	return nil, fmt.Errorf("sources: %s after %d attempts: %w", c.policy.Code, attempts, lastErr)
}

func (c *Client) do(ctx context.Context, u *url.URL) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("sources: build request: %w", err)
	}
	req.Header.Set("User-Agent", c.policy.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json,application/pdf;q=0.9,*/*;q=0.1")
	req.Header.Set("Accept-Language", "en,ur;q=0.8")
	// We ask for gzip explicitly so the transport does not decode it for us:
	// decoding ourselves means the size cap applies to the *decompressed*
	// bytes, which is what protects us from a tiny gzip bomb.
	req.Header.Set("Accept-Encoding", "gzip")

	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &fetchError{kind: errNetwork, err: err}
	}
	defer resp.Body.Close()

	ctype := normaliseContentType(resp.Header.Get("Content-Type"))
	body, err := readResponse(resp, c.policy.MaxBytes)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return nil, err
		}
		return nil, &fetchError{kind: errNetwork, err: err}
	}
	// The header is a claim, not a fact. Portals routinely serve a PDF from a
	// ".html" endpoint or label a document "text/html"; trusting the header
	// would hand binary bytes to an HTML parser and, later, to a browser. When
	// the bytes say PDF or an image, the bytes win.
	ctype = reconcileContentType(ctype, body)

	r := &Response{URL: resp.Request.URL.String(), Status: resp.StatusCode, ContentType: ctype, Body: body, FetchedAt: time.Now()}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode == http.StatusRequestTimeout:
		return nil, &fetchError{kind: errThrottled, status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	case resp.StatusCode >= 500:
		return nil, &fetchError{kind: errServer, status: resp.StatusCode}
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return nil, &fetchError{kind: errBlocked, status: resp.StatusCode}
	case resp.StatusCode == http.StatusNotFound:
		return nil, &fetchError{kind: errNotFound, status: resp.StatusCode}
	case resp.StatusCode >= 400:
		return nil, &fetchError{kind: errClient, status: resp.StatusCode}
	}

	if !c.typeAllowed(ctype) {
		return nil, fmt.Errorf("%w: %s (from %s)", ErrBadContentType, ctype, u.Host)
	}
	c.log.Debug("fetch ok", "source", c.policy.Code, "url", u.String(),
		"status", resp.StatusCode, "bytes", len(body), "type", ctype,
		"ms", time.Since(start).Milliseconds())
	return r, nil
}

// ---- robots ----------------------------------------------------------------

func (c *Client) ensureRobots(ctx context.Context, u *url.URL) error {
	c.robotsMu.RLock()
	fresh := c.robotsAt.After(time.Now().Add(-c.policy.RobotsTTL)) && (c.robots != nil || c.robotsErr != nil)
	c.robotsMu.RUnlock()
	if fresh {
		return nil
	}

	robotsURL := &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/robots.txt"}
	r, err := c.fetchRobots(ctx, robotsURL.String())

	c.robotsMu.Lock()
	c.robots, c.robotsErr, c.robotsAt = r, err, time.Now()
	c.robotsMu.Unlock()

	// A missing robots.txt means "no rules", not "forbidden".
	if err != nil && !errors.Is(err, errRobotsNotFound) {
		return nil // transient failure: proceed, the ToS gate still applies
	}
	return nil
}

var errRobotsNotFound = errors.New("robots.txt not found")

func (c *Client) fetchRobots(ctx context.Context, raw string) (*Robots, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.policy.UserAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return &Robots{FetchedAt: time.Now()}, errRobotsNotFound
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("robots.txt status %d", resp.StatusCode)
	}
	body, err := readResponse(resp, 512<<10)
	if err != nil {
		return nil, err
	}
	return ParseRobots(strings.NewReader(string(body)), time.Now()), nil
}

func (c *Client) robotsAllows(u *url.URL) bool {
	c.robotsMu.RLock()
	r := c.robots
	c.robotsMu.RUnlock()
	if r == nil {
		return true
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return r.Allowed(path)
}

// Robots exposes the parsed file for the admin UI.
func (c *Client) Robots() *Robots {
	c.robotsMu.RLock()
	defer c.robotsMu.RUnlock()
	return c.robots
}

// ---- helpers ---------------------------------------------------------------

func (c *Client) typeAllowed(ctype string) bool {
	if len(c.policy.AllowedTypes) == 0 {
		return true
	}
	for _, t := range c.policy.AllowedTypes {
		if strings.EqualFold(ctype, t) {
			return true
		}
	}
	return false
}

// reconcileContentType prefers what the body actually is over what the server
// said, but only in the direction that matters for safety: a declared textual
// type that is really a PDF/zip/image is corrected, while a declared PDF that
// sniffs as text/html is left alone (the parser will reject it, and the PDF
// name is the more useful error).
func reconcileContentType(declared string, body []byte) string {
	textual := declared == "" || strings.HasPrefix(declared, "text/") ||
		declared == "application/json" || declared == "application/xhtml+xml"
	if !textual || len(body) < 4 {
		return declared
	}
	switch sniffed := normaliseContentType(http.DetectContentType(peek(body, 512))); {
	case sniffed == "application/pdf", sniffed == "application/zip",
		strings.HasPrefix(sniffed, "image/"):
		return sniffed
	default:
		return declared
	}
}

func peek(b []byte, n int) []byte {
	if len(b) < n {
		return b
	}
	return b[:n]
}

func normaliseContentType(h string) string {
	base, _, _ := strings.Cut(h, ";")
	return strings.ToLower(strings.TrimSpace(base))
}

// readResponse applies the size cap to the decoded body.
func readResponse(resp *http.Response, max int64) ([]byte, error) {
	var r io.Reader = resp.Body
	switch enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))); enc {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("%w: bad gzip body: %v", ErrBadContentType, err)
		}
		defer zr.Close()
		r = zr
	default:
		return nil, fmt.Errorf("%w: unsupported content-encoding %q", ErrBadContentType, enc)
	}
	return readCapped(r, max)
}

func readCapped(r io.Reader, max int64) ([]byte, error) {
	if max <= 0 {
		max = 25 << 20
	}
	limited := io.LimitReader(r, max+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, ErrTooLarge
	}
	return body, nil
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := time.ParseDuration(v + "s"); err == nil {
		return secs
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

type errKind int

const (
	errNetwork errKind = iota
	errServer
	errThrottled
	errBlocked
	errNotFound
	errClient
)

type fetchError struct {
	kind       errKind
	status     int
	retryAfter time.Duration
	err        error
}

func (e *fetchError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("http status %d", e.status)
}

func (e *fetchError) Unwrap() error { return e.err }

func isRetryable(err error) bool {
	var fe *fetchError
	if errors.As(err, &fe) {
		switch fe.kind {
		case errNetwork, errServer, errThrottled:
			return true
		}
		return false
	}
	return false
}

func isServerFailure(err error) bool {
	var fe *fetchError
	return errors.As(err, &fe) && fe.kind == errServer
}
