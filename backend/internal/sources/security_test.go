package sources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Spec §10 security row. The individual guards are covered in guard_test.go and
// client_test.go; what follows are the cases where two layers have to agree, so
// a change in one does not quietly open the other.

// TestCheckRedirectRerunsTheGuard is the SSRF case that only a redirect check
// catches: the first URL is an ordinary public page, and the portal's own 302
// points at the cloud metadata service. Validating only the URL the operator
// typed would fetch the instance credentials.
//
// It is tested at the guard rather than through the client because the client
// tests run with AllowPrivate=true (they must reach an httptest server on
// 127.0.0.1), and that flag relaxes the range check the metadata address
// depends on. The production policy is what matters here.
func TestCheckRedirectRerunsTheGuard(t *testing.T) {
	g := NewGuard()
	first, err := http.NewRequest(http.MethodGet, "https://www.cda.gov.pk/tenders", nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := []string{
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"http://[::1]/admin",
		"http://10.0.0.5/internal",
		"http://192.168.1.1/router",
		"file:///etc/passwd",
	}
	for _, target := range cases {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			// A target http.NewRequest itself refuses cannot be fetched either.
			continue
		}
		if err := g.CheckRedirect(req, []*http.Request{first}); !errors.Is(err, ErrBlockedURL) {
			t.Errorf("redirect to %s = %v, want ErrBlockedURL", target, err)
		}
	}

	// A redirect to another public page is fine: the guard must not break
	// ordinary crawling.
	ok, err := http.NewRequest(http.MethodGet, "https://nust.edu.pk/tender/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.CheckRedirect(ok, []*http.Request{first}); err != nil {
		t.Errorf("public redirect blocked: %v", err)
	}
}

// TestRedirectChainIsCapped keeps a redirect loop from becoming a way to spin
// the crawler forever against one host.
func TestRedirectChainIsCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Never-ending chain.
		http.Redirect(w, r, fmt.Sprintf("%s/hop%d", srvURL(r), hopNumber(r)), http.StatusFound)
	}))
	defer srv.Close()

	_, err := testClient(t, Policy{}).Get(context.Background(), srv.URL+"/tenders")
	if err == nil {
		t.Fatal("an unbounded redirect chain was followed to completion")
	}
}

func srvURL(r *http.Request) string { return "http://" + r.Host }

func hopNumber(r *http.Request) int {
	var n int
	_, _ = fmt.Sscanf(r.URL.Path, "/hop%d", &n)
	return n + 1
}

// TestContentTypeConfusionIsRefused covers the "a portal serves a PDF listing as
// text/html" half of the confusion problem: the client must key on the declared
// type, and must refuse a binary blob it cannot parse rather than hand it to a
// HTML parser.
func TestContentTypeConfusionIsRefused(t *testing.T) {
	cases := []struct{ contentType, why string }{
		{"application/octet-stream", "an untyped blob is not a listing"},
		{"image/png", "an image is not a listing"},
		{"application/zip", "a zip is not a listing"},
		{"text/vnd.ms-word", "a binary document is not a listing"},
	}
	for _, tc := range cases {
		t.Run(tc.contentType, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/robots.txt" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n\x00binary"))
			}))
			defer srv.Close()

			_, err := testClient(t, Policy{}).Get(context.Background(), srv.URL+"/tenders")
			if !errors.Is(err, ErrBadContentType) {
				t.Fatalf("%s: err = %v, want ErrBadContentType", tc.why, err)
			}
		})
	}
}

// TestContentTypeSniffingIgnoresTheHeaderAlone: a portal that labels a PDF
// download "text/html" must not have its bytes parsed as markup. The client
// re-checks the leading bytes, so the declared type is a claim, not a fact.
func TestContentTypeSniffingIgnoresTheHeaderAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n1 0 obj"))
	}))
	defer srv.Close()

	resp, err := testClient(t, Policy{}).Get(context.Background(), srv.URL+"/notice.pdf")
	if err != nil {
		// Refusing outright is also correct.
		return
	}
	if resp.ContentType == "text/html" {
		t.Fatal("a PDF body labelled text/html was accepted as HTML")
	}
	if !strings.HasPrefix(strings.ToLower(resp.ContentType), "application/pdf") {
		t.Fatalf("sniffed content type = %q, want application/pdf", resp.ContentType)
	}
}

// TestOversizedResponseIsCutOffBeforeItIsBuffered checks the size cap applies to
// what actually arrives, not to the advertised Content-Length — a portal that
// lies about the length must not be able to fill memory.
func TestOversizedResponseIsCutOffBeforeItIsBuffered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		// No Content-Length: chunked, and far larger than the cap.
		w.WriteHeader(http.StatusOK)
		chunk := strings.Repeat("a", 64*1024)
		for i := 0; i < 64; i++ { // 4 MiB against a 2 MiB default cap
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	p := DefaultPolicy("test")
	p.RateLimitRPM, p.Burst = 6000, 100
	p.MaxBytes = 1 << 20 // 1 MiB, so the test streams 4 MiB against it
	c := NewClient(p, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.guard.AllowPrivate = true

	_, err := c.Get(context.Background(), srv.URL+"/tenders")
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge for a stream with no declared length", err)
	}
}
