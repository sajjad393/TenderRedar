package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/storage"
)

type stubDocuments struct {
	row documentRow
	err error
}

func (s stubDocuments) DocumentForDownload(context.Context, string) (documentRow, error) {
	return s.row, s.err
}

// documentServer wires a router with a real local store, so the signed URL is
// actually minted and can be verified — a stub that returned "signed!" would
// test nothing.
func documentServer(t *testing.T, docs documentStore, store storage.Store, cfg *config.Config) http.Handler {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{
			Env: "development", StorageSignTTL: 5 * time.Minute,
			StorageRoot: t.TempDir(), StorageSignKey: "0123456789abcdef0123456789abcdef",
		}
	}
	return NewRouter(&Server{
		Cfg:       cfg,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Documents: docs,
		Store:     store,
	})
}

func newLocalStore(t *testing.T) *storage.Local {
	t.Helper()
	s, err := storage.NewLocal(filepath.Join(t.TempDir(), "store"),
		[]byte("0123456789abcdef0123456789abcdef"), 8<<20)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return s
}

func getJSON(t *testing.T, h http.Handler, path string) (int, documentLink) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var link documentLink
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &link)
	}
	return rec.Code, link
}

func TestDocumentURLServesCleanVerifiedCopy(t *testing.T) {
	store := newLocalStore(t)
	put, err := store.PutDocument("TR-000142", 1, []byte("%PDF-1.4 notice"), "application/pdf")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	key := put.RelPath
	size := put.Size

	h := documentServer(t, stubDocuments{row: documentRow{
		ID: "11111111-1111-1111-1111-111111111111", OriginalURL: "https://www.cda.gov.pk/n.pdf",
		StorageKey: &key, ScanStatus: "clean", CopyAllowed: true, IsPublished: true,
		MimeType: strptr("application/pdf"), FileSize: &size,
	}}, store, nil)

	code, link := getJSON(t, h, "/api/v1/documents/11111111-1111-1111-1111-111111111111/url")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if !link.Hosted || link.DownloadURL == "" {
		t.Fatalf("expected a hosted copy, got %+v", link)
	}
	if link.ExpiresAt == "" {
		t.Fatal("a signed URL must state when it expires")
	}
	// The URL must actually verify against the store's HMAC.
	if err := store.VerifySignature(key, expOf(t, link.DownloadURL), sigOf(t, link.DownloadURL), time.Now()); err != nil {
		t.Fatalf("signed URL does not verify: %v", err)
	}
}

func TestDocumentURLRefusesUnverifiableCopies(t *testing.T) {
	key := "docs/TR-000142/1/deadbeef.pdf"
	cases := []struct {
		name    string
		row     documentRow
		reason  string
		hosted  bool
		present bool
	}{
		{
			name:   "link-only source",
			row:    documentRow{StorageKey: strptr(key), ScanStatus: "clean", CopyAllowed: false},
			reason: "linking only",
		},
		{
			name:   "infected",
			row:    documentRow{StorageKey: strptr(key), ScanStatus: "infected", CopyAllowed: true},
			reason: "malware",
		},
		{
			name:   "never scanned",
			row:    documentRow{StorageKey: strptr(key), ScanStatus: "pending", CopyAllowed: true},
			reason: "verified clean",
		},
		{
			name:   "no copy stored",
			row:    documentRow{StorageKey: nil, ScanStatus: "clean", CopyAllowed: true},
			reason: "no local copy",
		},
		{
			name:   "row outlived the file",
			row:    documentRow{StorageKey: strptr(key), ScanStatus: "clean", CopyAllowed: true},
			reason: "unavailable",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.row.ID = "22222222-2222-2222-2222-222222222222"
			c.row.OriginalURL = "https://www.cda.gov.pk/n.pdf"
			// Scan-status cases need the file present, otherwise they would pass
			// for the wrong reason.
			store := newLocalStore(t)
			if c.row.ScanStatus != "pending" && c.row.StorageKey != nil && c.name != "row outlived the file" {
				if _, err := store.Put("docs/TR-000142/1", []byte("%PDF-1.4 notice"), "application/pdf"); err != nil {
					t.Fatalf("put: %v", err)
				}
			}
			if c.name == "row outlived the file" {
				// key points at a path that was never written
			}
			h := documentServer(t, stubDocuments{row: c.row}, store, nil)
			code, link := getJSON(t, h, "/api/v1/documents/22222222-2222-2222-2222-222222222222/url")
			if code != http.StatusOK {
				t.Fatalf("status = %d", code)
			}
			if link.Hosted {
				t.Fatal("no copy should be offered")
			}
			if !strings.Contains(link.Reason, c.reason) {
				t.Fatalf("reason = %q, want it to mention %q", link.Reason, c.reason)
			}
			// The original link is always offered: that is the legal fallback.
			if link.OriginalURL == "" {
				t.Fatal("original_url must always be present")
			}
		})
	}
}

// TestDocumentURLAllowUnscannedIsDevelopmentOnly is the escape hatch's guard:
// with the switch on, a 'skipped' document may be served in development — but
// the same config is rejected by the config layer in production (see
// config.TestAllowUnscannedRejectedOutsideDevelopment).
func TestDocumentURLAllowUnscannedIsDevelopmentOnly(t *testing.T) {
	store := newLocalStore(t)
	put, err := store.PutDocument("TR-000142", 1, []byte("%PDF-1.4 scan"), "application/pdf")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	key := put.RelPath
	row := documentRow{
		ID: "33333333-3333-3333-3333-333333333333", OriginalURL: "https://www.cda.gov.pk/n.pdf",
		StorageKey: &key, ScanStatus: "skipped", CopyAllowed: true, IsPublished: true,
	}

	off := &config.Config{Env: "development", StorageSignTTL: time.Minute,
		StorageRoot: t.TempDir(), StorageSignKey: "0123456789abcdef0123456789abcdef"}
	if code, link := getJSON(t, documentServer(t, stubDocuments{row: row}, store, off),
		"/api/v1/documents/33333333-3333-3333-3333-333333333333/url"); code != http.StatusOK || link.Hosted {
		t.Fatalf("without the switch: code=%d hosted=%v", code, link.Hosted)
	}

	on := *off
	on.AllowUnscannedDocuments = true
	if code, link := getJSON(t, documentServer(t, stubDocuments{row: row}, store, &on),
		"/api/v1/documents/33333333-3333-3333-3333-333333333333/url"); code != http.StatusOK || !link.Hosted {
		t.Fatalf("with the switch: code=%d hosted=%v (%s)", code, link.Hosted, link.Reason)
	}
}

func TestDocumentURLNotFound(t *testing.T) {
	h := documentServer(t, stubDocuments{err: errDocumentNotFound}, newLocalStore(t), nil)
	if code, _ := getJSON(t, h, "/api/v1/documents/44444444-4444-4444-4444-444444444444/url"); code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}
}

func TestDocumentURLUnavailable(t *testing.T) {
	// Store unreachable is a 503, not a 404: the difference matters to retries.
	h := documentServer(t, stubDocuments{err: errors.New("connection refused")}, newLocalStore(t), nil)
	if code, _ := getJSON(t, h, "/api/v1/documents/44444444-4444-4444-4444-444444444444/url"); code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
}

func TestDocumentURLWithoutStorage(t *testing.T) {
	h := NewRouter(&Server{
		Cfg: &config.Config{Env: "development"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if code, _ := getJSON(t, h, "/api/v1/documents/55555555-5555-5555-5555-555555555555/url"); code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
}

func TestDocumentURLRejectsBadTTL(t *testing.T) {
	store := newLocalStore(t)
	put, _ := store.PutDocument("TR-000142", 1, []byte("%PDF-1.4"), "application/pdf")
	key := put.RelPath
	h := documentServer(t, stubDocuments{row: documentRow{
		ID: "66666666-6666-6666-6666-666666666666", OriginalURL: "https://x/n.pdf",
		StorageKey: &key, ScanStatus: "clean", CopyAllowed: true, IsPublished: true,
	}}, store, nil)

	if code, _ := getJSON(t, h, "/api/v1/documents/66666666-6666-6666-6666-666666666666/url?ttl=abc"); code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
	// A caller may shorten a link, never lengthen it.
	_, link := getJSON(t, h, "/api/v1/documents/66666666-6666-6666-6666-666666666666/url?ttl=86400")
	exp, err := strconv.ParseInt(expOf(t, link.DownloadURL), 10, 64)
	if err != nil {
		t.Fatalf("exp is not a number: %v", err)
	}
	if exp > time.Now().Add(6*time.Minute).Unix() {
		t.Fatalf("ttl=86400 extended the signature past the configured 5m: exp=%d", exp)
	}
}

func strptr(v string) *string { return &v }

func expOf(t *testing.T, signed string) string {
	t.Helper()
	return queryValue(t, signed, "exp")
}

func sigOf(t *testing.T, signed string) string {
	t.Helper()
	return queryValue(t, signed, "sig")
}

func queryValue(t *testing.T, raw, name string) string {
	t.Helper()
	i := strings.Index(raw, name+"=")
	if i < 0 {
		t.Fatalf("%s missing from %q", name, raw)
	}
	rest := raw[i+len(name)+1:]
	if j := strings.IndexByte(rest, '&'); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// TestSignedFilesRouteServesTheCopy proves the two halves agree: the URL the
// endpoint mints is the URL the /files route accepts, and a tampered signature
// is rejected.
func TestSignedFilesRouteServesTheCopy(t *testing.T) {
	store := newLocalStore(t)
	put, err := store.PutDocument("TR-000142", 1, []byte("%PDF-1.4 real bytes"), "application/pdf")
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	key := put.RelPath
	h := documentServer(t, stubDocuments{row: documentRow{
		ID: "77777777-7777-7777-7777-777777777777", OriginalURL: "https://x/n.pdf",
		StorageKey: &key, ScanStatus: "clean", CopyAllowed: true, IsPublished: true,
	}}, store, nil)

	_, link := getJSON(t, h, "/api/v1/documents/77777777-7777-7777-7777-777777777777/url")
	if !link.Hosted {
		t.Fatalf("expected hosted copy: %s", link.Reason)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, link.DownloadURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", link.DownloadURL, rec.Code)
	}
	if got := rec.Body.String(); got != "%PDF-1.4 real bytes" {
		t.Fatalf("body = %q", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("content-type = %q", ct)
	}
	if csp := rec.Header().Get("X-Content-Type-Options"); csp != "nosniff" {
		t.Fatalf("nosniff missing: %q", csp)
	}

	// Tamper with the signature: the route must refuse.
	bad := strings.Replace(link.DownloadURL, "sig=", "sig=x", 1)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, bad, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tampered signature = %d, want 403", rec.Code)
	}
}
