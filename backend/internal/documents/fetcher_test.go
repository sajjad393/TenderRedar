package documents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/sources"
)

type stubGetter struct {
	resp *sources.Response
	err  error
}

func (s stubGetter) Get(context.Context, string) (*sources.Response, error) { return s.resp, s.err }

func TestFetcherHashesAndTypes(t *testing.T) {
	body := []byte("%PDF-1.4 fake notice")
	f := &Fetcher{Client: stubGetter{resp: &sources.Response{
		URL: "https://www.cda.gov.pk/notice.pdf", Status: 200,
		ContentType: "application/pdf; charset=binary", Body: body,
	}}}

	doc, err := f.Fetch(context.Background(), "https://www.cda.gov.pk/notice.pdf")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.ContentType != "application/pdf" {
		t.Fatalf("content type = %q", doc.ContentType)
	}
	if doc.Size != int64(len(body)) {
		t.Fatalf("size = %d", doc.Size)
	}
	if want := sha256Hex(body); doc.SHA256 != want {
		t.Fatalf("sha256 = %s, want %s (hashing must cover the body only)", doc.SHA256, want)
	}
	if !doc.IsPDF() {
		t.Fatal("IsPDF should be true")
	}
}

func TestFetcherRejectsUnsupportedTypes(t *testing.T) {
	cases := []struct{ ct, url string }{
		{"application/zip", "https://x.gov.pk/notice.zip"},
		{"application/x-msdownload", "https://x.gov.pk/notice.exe"},
		{"video/mp4", "https://x.gov.pk/notice.mp4"},
		{"", "https://x.gov.pk/notice.dat"},
	}
	for _, c := range cases {
		f := &Fetcher{Client: stubGetter{resp: &sources.Response{ContentType: c.ct, Body: []byte("x")}}}
		if _, err := f.Fetch(context.Background(), c.url); !errors.Is(err, ErrUnsupportedDocument) {
			t.Fatalf("%s: err = %v, want ErrUnsupportedDocument", c.ct, err)
		}
	}
}

func TestFetcherInfersTypeFromExtension(t *testing.T) {
	f := &Fetcher{Client: stubGetter{resp: &sources.Response{
		ContentType: "application/octet-stream", Body: []byte("%PDF-1.4"),
	}}}
	doc, err := f.Fetch(context.Background(), "https://x.gov.pk/NoticeFile.PDF")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.ContentType != "application/pdf" {
		t.Fatalf("content type = %q", doc.ContentType)
	}
}

func TestFetcherRejectsNonHTTP(t *testing.T) {
	f := &Fetcher{Client: stubGetter{}}
	for _, u := range []string{"file:///etc/passwd", "javascript:alert(1)", "ftp://x.gov.pk/a.pdf"} {
		if _, err := f.Fetch(context.Background(), u); err == nil {
			t.Fatalf("%s should be rejected", u)
		}
	}
}

func TestFetcherPropagatesClientErrors(t *testing.T) {
	blocked := errors.New("sources: host resolves to a private address")
	f := &Fetcher{Client: stubGetter{err: blocked}}
	if _, err := f.Fetch(context.Background(), "https://127.0.0.1/a.pdf"); !errors.Is(err, blocked) {
		t.Fatalf("err = %v, want the client's error", err)
	}
}

// TestFetcherGoesThroughTheGuard documents that production wiring is the guarded
// client, not a bare http.Client.
func TestFetcherGoesThroughTheGuard(t *testing.T) {
	client := sources.NewClient(sources.Policy{
		Code: "cda", Timeout: 2 * time.Second, MaxBytes: 1 << 20,
	}, nil)
	// A loopback URL must be refused by the SSRF guard before any socket opens.
	_, err := (&Fetcher{Client: client}).Fetch(context.Background(), "http://127.0.0.1:8080/a.pdf")
	var dnsErr *net.DNSError
	if err == nil {
		t.Fatal("the guard must block loopback document URLs")
	}
	if errors.As(err, &dnsErr) {
		t.Fatal("expected a guard error, not a raw DNS error")
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
