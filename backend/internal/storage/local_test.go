package storage

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newStore(t *testing.T) *Local {
	t.Helper()
	l, err := NewLocal(t.TempDir(), []byte("0123456789abcdef0123456789abcdef"), 1<<20)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	return l
}

func TestPutRawLayoutAndDedup(t *testing.T) {
	l := newStore(t)
	at := time.Date(2026, 12, 19, 9, 30, 0, 0, time.UTC)
	body := []byte("<html>epms tender list</html>")

	first, err := l.PutRaw("epms", "TS0000083038E", at, body, "text/html; charset=utf-8")
	if err != nil {
		t.Fatalf("PutRaw: %v", err)
	}
	if want := "raw/epms/2026/12/TS0000083038E/"; !strings.HasPrefix(first.RelPath, want) {
		t.Fatalf("rel path = %q, want prefix %q", first.RelPath, want)
	}
	if !strings.HasSuffix(first.RelPath, ".html") {
		t.Fatalf("rel path = %q, want .html suffix", first.RelPath)
	}
	if first.Deduplicated {
		t.Fatal("first write must not be reported as deduplicated")
	}
	if !l.Exists(first.RelPath) {
		t.Fatal("object should exist after PutRaw")
	}

	second, err := l.PutRaw("epms", "TS0000083038E", at, body, "text/html")
	if err != nil {
		t.Fatalf("PutRaw (repeat): %v", err)
	}
	if second.RelPath != first.RelPath || second.SHA256 != first.SHA256 {
		t.Fatalf("content addressing broken: %+v vs %+v", first, second)
	}
	if !second.Deduplicated {
		t.Fatal("second write of identical bytes should be deduplicated")
	}
}

func TestPutDocumentVersioned(t *testing.T) {
	l := newStore(t)
	res, err := l.PutDocument("TR-000142", 2, []byte("%PDF-1.7 fake"), "application/pdf")
	if err != nil {
		t.Fatalf("PutDocument: %v", err)
	}
	if !strings.HasPrefix(res.RelPath, "docs/TR-000142/2/") || !strings.HasSuffix(res.RelPath, ".pdf") {
		t.Fatalf("unexpected doc path %q", res.RelPath)
	}
	if _, err := l.PutDocument("TR-000142", 0, []byte("x"), "application/pdf"); err == nil {
		t.Fatal("version 0 must be rejected")
	}
}

func TestTraversalIsRejected(t *testing.T) {
	l := newStore(t)
	bad := []string{"../../etc/passwd", "/etc/passwd", "raw/../../escape", "", "a\x00b"}
	for _, rel := range bad {
		if _, err := l.Abs(rel); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("Abs(%q) err = %v, want ErrUnsafePath", rel, err)
		}
	}
	// Attacker-controlled external IDs from a scraped listing
	for _, id := range []string{"../../x", "P25175/../../x", "P 25175", "P25175;rm -rf /"} {
		if _, err := l.PutRaw("epads", id, time.Now(), []byte("x"), "text/html"); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("PutRaw(externalID=%q) err = %v, want ErrUnsafePath", id, err)
		}
	}
}

func TestMaxSizeEnforced(t *testing.T) {
	l, err := NewLocal(t.TempDir(), []byte("0123456789abcdef0123456789abcdef"), 8)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.PutRaw("cda", "1", time.Now(), []byte("too large for the limit"), "text/html"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestSignedURLRoundTrip(t *testing.T) {
	l := newStore(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	res, err := l.PutDocument("TR-000001", 1, []byte("%PDF-1.7"), "application/pdf")
	if err != nil {
		t.Fatal(err)
	}

	signed, err := l.SignPath(res.RelPath, 10*time.Minute, now)
	if err != nil {
		t.Fatalf("SignPath: %v", err)
	}
	if !strings.HasPrefix(signed, "/files/docs/TR-000001/1/") {
		t.Fatalf("signed url = %q", signed)
	}

	rel, exp, sig := parseSigned(t, signed)
	if err := l.VerifySignature(rel, exp, sig, now.Add(time.Minute)); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := l.VerifySignature(rel, exp, sig, now.Add(11*time.Minute)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("expired signature accepted: %v", err)
	}
	if err := l.VerifySignature(rel, exp, "tampered", now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("forged signature accepted: %v", err)
	}
	// Path swapped under the same signature must fail
	if err := l.VerifySignature("docs/OTHER/1/x.pdf", exp, sig, now); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("signature reused for another path: %v", err)
	}
}

func TestServeHTTPSigned(t *testing.T) {
	l := newStore(t)
	now := time.Now()
	res, err := l.PutDocument("TR-000002", 1, []byte("<html>raw snapshot</html>"), "text/html")
	if err != nil {
		t.Fatal(err)
	}
	signed, err := l.SignPath(res.RelPath, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}

	// Unsigned request is refused
	rec := httptest.NewRecorder()
	l.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+res.RelPath, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unsigned request code = %d, want 403", rec.Code)
	}

	// Signed request streams the bytes, and scraped HTML is forced to download
	rec = httptest.NewRecorder()
	l.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, signed, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("signed request code = %d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "<html>raw snapshot</html>" {
		t.Fatalf("body = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment" {
		t.Fatalf("Content-Disposition = %q, want attachment", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got == "" {
		t.Fatal("scraped HTML must be sandboxed with a CSP")
	}
}

func TestUsageAndDelete(t *testing.T) {
	l := newStore(t)
	if _, err := l.PutRaw("rda", "auction-1", time.Now(), []byte("notice"), "text/html"); err != nil {
		t.Fatal(err)
	}
	files, bytes, err := l.Usage()
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if files != 1 || bytes != int64(len("notice")) {
		t.Fatalf("usage = %d files / %d bytes", files, bytes)
	}
	rel := "raw/rda/" + time.Now().UTC().Format("2006") + "/" + time.Now().UTC().Format("01") + "/auction-1/" +
		shaOf(t, []byte("notice")) + ".html"
	if err := l.Delete(rel); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := l.Delete(rel); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete err = %v, want ErrNotFound", err)
	}
}

func parseSigned(t *testing.T, signed string) (rel, exp, sig string) {
	t.Helper()
	u, err := http.NewRequest(http.MethodGet, signed, nil)
	if err != nil {
		t.Fatalf("parse signed url: %v", err)
	}
	return strings.TrimPrefix(u.URL.Path, "/files/"), u.URL.Query().Get("exp"), u.URL.Query().Get("sig")
}

func shaOf(t *testing.T, b []byte) string {
	t.Helper()
	l := newStore(t)
	res, err := l.PutRaw("x", "y", time.Now(), b, "text/html")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(filepath.Base(res.RelPath), ".html")
}

// TestServedBytesCannotBeReinterpreted closes the content-type half of the
// download path: whatever the stored file claims, the response must tell the
// browser the truth and forbid it from sniffing something else. A notice PDF
// served as text/html is how an uploaded document becomes script in our origin.
func TestServedBytesCannotBeReinterpreted(t *testing.T) {
	l := newStore(t)
	cases := []struct {
		body        []byte
		declared    string
		wantType    string
		disposition string
	}{
		{[]byte("%PDF-1.7\n1 0 obj"), "application/pdf", "application/pdf", "attachment"},
		// A file we were told is HTML but which begins with a PDF magic number:
		// the leading bytes win.
		{[]byte("%PDF-1.4\n%âãÏÓ"), "text/html", "application/pdf", "attachment"},
		// An image, likewise, must never be served as markup.
		{[]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), "text/html", "image/png", "attachment"},
	}
	for _, tc := range cases {
		res, err := l.PutRaw("tests", "notice", time.Now(), tc.body, tc.declared)
		if err != nil {
			t.Fatalf("PutRaw: %v", err)
		}
		signed, err := l.SignPath(res.RelPath, time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		l.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, signed, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: code = %d", tc.wantType, rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q, want nosniff", tc.wantType, got)
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.wantType) {
			t.Errorf("%s: served as %q, want %q", tc.declared, got, tc.wantType)
		}
		if got := rec.Header().Get("Content-Disposition"); got != tc.disposition {
			t.Errorf("%s: Content-Disposition = %q, want %q", tc.wantType, got, tc.disposition)
		}
	}
}
