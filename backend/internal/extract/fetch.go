package extract

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tenderradar/backend/internal/sources"
)

// ErrNeedsRenderer means the page needs JavaScript and no renderer is
// configured. It is a first-class error: the honest answer is "this site needs
// a browser", not an empty result that looks like a successful run.
var ErrNeedsRenderer = errors.New("extract: page needs javascript rendering and no renderer is configured")

// Renderer renders a URL in a real browser and returns the resulting HTML.
type Renderer interface {
	Render(ctx context.Context, url string) ([]byte, error)
}

// PDFTexter turns a PDF into text; the existing documents.Extractor satisfies it.
type PDFTexter interface {
	ExtractText(ctx context.Context, pdf []byte) (string, error)
}

// Fetcher retrieves a URL for extraction.
type Fetcher interface {
	Fetch(ctx context.Context, method, rawURL, domain string, cfg FetchOptions) (Page, error)
}

// FetchOptions are the per-site politeness settings.
type FetchOptions struct {
	RateLimitRPM  int
	Delay         time.Duration
	RespectRobots bool
	RenderJS      bool
	MaxBytes      int64
}

// HTTPFetcher is the production fetcher: the project's existing sources.Client
// behind a per-site policy, plus the optional browser renderer.
//
// Nothing here re-implements politeness or SSRF defence. Every URL a user
// registers goes through the same Guard, robots cache, rate limiter, retry and
// circuit breaker that a government portal does, which is the only way a
// user-supplied URL is safe to fetch at all.
type HTTPFetcher struct {
	Logger   *slog.Logger
	Renderer Renderer
	PDF      PDFTexter

	mu      sync.Mutex
	clients map[string]*sources.Client
}

// NewHTTPFetcher builds a fetcher.
func NewHTTPFetcher(logger *slog.Logger) *HTTPFetcher {
	return &HTTPFetcher{Logger: logger, clients: map[string]*sources.Client{}}
}

func (f *HTTPFetcher) clientFor(key string, opts FetchOptions) *sources.Client {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clients == nil {
		f.clients = map[string]*sources.Client{}
	}
	if c, ok := f.clients[key]; ok {
		return c
	}
	p := sources.DefaultPolicy("site:" + key)
	if opts.RateLimitRPM > 0 {
		p.RateLimitRPM = opts.RateLimitRPM
		p.Burst = 1
	}
	if opts.MaxBytes > 0 {
		p.MaxBytes = opts.MaxBytes
	}
	p.Timeout = 30 * time.Second
	p.RetryAttempts = 2
	p.AllowedTypes = []string{
		"text/html", "application/xhtml+xml", "application/json", "application/xml",
		"text/xml", "application/rss+xml", "application/atom+xml", "text/csv",
		"text/plain", "application/pdf",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.ms-excel", "application/octet-stream",
	}
	c := sources.NewClient(p, f.Logger)
	f.clients[key] = c
	return c
}

// Fetch retrieves one page.
func (f *HTTPFetcher) Fetch(ctx context.Context, method, rawURL, domain string, opts FetchOptions) (Page, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return Page{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return Page{}, fmt.Errorf("%w: only http and https can be collected", ErrInvalid)
	}
	// The registered domain is an allowlist: a config that points at another
	// host is either a mistake or an attempt to make our fetcher reach somewhere
	// it was never approved to reach.
	if domain != "" && !strings.EqualFold(strings.TrimPrefix(u.Hostname(), "www."), domain) {
		if !strings.HasSuffix(strings.ToLower(u.Hostname()), "."+strings.ToLower(domain)) {
			return Page{}, fmt.Errorf("%w: %s is not on the registered domain %s", ErrInvalid, u.Hostname(), domain)
		}
	}

	key := domain
	if key == "" {
		key = u.Hostname()
	}
	if opts.RenderJS {
		if f.Renderer == nil {
			return Page{}, ErrNeedsRenderer
		}
		body, err := f.Renderer.Render(ctx, rawURL)
		if err != nil {
			return Page{}, err
		}
		return Page{URL: rawURL, ContentType: "text/html", Status: 200, Body: body,
			FetchedAt: time.Now().UTC(), Rendered: true}, nil
	}

	c := f.clientFor(key, opts)
	resp, err := c.Get(ctx, rawURL)
	if err != nil {
		return Page{}, err
	}
	page := Page{
		URL: resp.URL, ContentType: resp.ContentType, Body: resp.Body,
		Status: resp.Status, FetchedAt: resp.FetchedAt,
	}

	// A PDF is text plus layout, so it goes through the existing text extractor
	// rather than being parsed as markup.
	if method == MethodPDF || strings.Contains(strings.ToLower(resp.ContentType), "pdf") {
		if f.PDF == nil {
			return Page{}, errors.New("extract: pdf text extraction is not configured")
		}
		text, err := f.PDF.ExtractText(ctx, resp.Body)
		if err != nil {
			return Page{}, err
		}
		page.Body = []byte(text)
	}
	return page, nil
}

// ResetRobots forgets cached robots.txt decisions so an operator who fixed a
// site's robots rules does not have to restart the worker.
func (f *HTTPFetcher) ResetRobots() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clients = map[string]*sources.Client{}
}
