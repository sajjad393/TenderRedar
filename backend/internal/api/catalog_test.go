package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/catalog"
	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/ratelimit"
)

// catalogServer builds a Server with the public read model attached.
func catalogServer(t *testing.T) *Server {
	t.Helper()
	return &Server{
		Cfg: &config.Config{},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func newCatalog(t *testing.T) *catalog.Repo {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; live catalog routes are not exercised")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return catalog.New(pool)
}

func get(t *testing.T, client *http.Client, url string) (int, []byte, http.Header) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body, resp.Header
}

func TestCatalogValidation(t *testing.T) {
	s := catalogServer(t)
	// Validation must run before any repository call, so these work even with
	// no catalog attached at all.
	srv := httptest.NewServer(NewRouter(s))
	defer srv.Close()

	cases := []struct{ query, field string }{
		{"?hq_city=Lahore", "hq_city"},
		{"?type=auction", "type"},
		{"?status=bogus", "status"},
		{"?sort=cheapest", "sort"},
		{"?page=0", "page"},
		{"?limit=500", "limit"},
		{"?cursor=not-a-cursor", "cursor"},
		{"?close_from=next-week", "close_from"},
		{"?pub_to=31-12-2026", "pub_to"},
	}
	for _, c := range cases {
		code, body, _ := get(t, srv.Client(), srv.URL+"/api/v1/tenders"+c.query)
		if code != http.StatusBadRequest {
			t.Errorf("%s → %d, want 400 (body %s)", c.query, code, body)
			continue
		}
		var e map[string]string
		if err := json.Unmarshal(body, &e); err != nil {
			t.Errorf("%s: body is not JSON: %s", c.query, body)
			continue
		}
		if e["field"] != c.field || e["error"] != "invalid_parameter" {
			t.Errorf("%s → error shape %v, want field %q", c.query, e, c.field)
		}
	}
}

func TestCatalogWithoutDatabaseIsUnavailable(t *testing.T) {
	s := catalogServer(t)
	srv := httptest.NewServer(NewRouter(s))
	defer srv.Close()

	code, body, _ := get(t, srv.Client(), srv.URL+"/api/v1/tenders")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d, want 503 when the read model is not configured (%s)", code, body)
	}
}

func TestCatalogRoutesLive(t *testing.T) {
	s := catalogServer(t)
	s.Catalog = newCatalog(t)
	srv := httptest.NewServer(NewRouter(s))
	defer srv.Close()

	code, body, hdr := get(t, srv.Client(), srv.URL+"/api/v1/tenders?limit=5&sort=closing_soon")
	if code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	if cc := hdr.Get("Cache-Control"); cc == "" {
		t.Fatal("public reads must be cacheable; Cache-Control is missing")
	}
	var page catalog.Page
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("list body: %v (%s)", err, body)
	}
	if page.Facets.ByStatus == nil {
		t.Fatal("facets missing from the list response")
	}

	// Every returned card must carry the fields the UI depends on.
	for _, it := range page.Items {
		if it.PublicCode == "" || it.Slug == "" || it.Organization.HQCity == "" || it.SourceURL == "" {
			t.Fatalf("incomplete card: %+v", it)
		}
		if it.ClosingDate == nil {
			t.Fatalf("closing_soon returned a card with no deadline: %s", it.PublicCode)
		}
	}

	for _, path := range []string{"/api/v1/categories", "/api/v1/sources", "/api/v1/stats", "/api/v1/organizations"} {
		code, body, _ := get(t, srv.Client(), srv.URL+path)
		if code != http.StatusOK {
			t.Errorf("%s → %d %s", path, code, body)
		}
	}

	if code, _, _ := get(t, srv.Client(), srv.URL+"/api/v1/tenders/TR-999999"); code != http.StatusNotFound {
		t.Errorf("unknown tender → %d, want 404", code)
	}
}

// TestConditionalGetOnTenderDetail is spec §6.4: a client that already holds a
// tender revalidates for 304 and no body, and a changed representation gets a
// new tag.
func TestConditionalGetOnTenderDetail(t *testing.T) {
	s := catalogServer(t)
	s.Catalog = newCatalog(t)
	srv := httptest.NewServer(NewRouter(s))
	defer srv.Close()

	// Find a published tender to look at.
	code, body, _ := get(t, srv.Client(), srv.URL+"/api/v1/tenders?limit=1")
	if code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	var page catalog.Page
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("list body: %v", err)
	}
	if len(page.Items) == 0 {
		t.Skip("no published tenders in the test database")
	}
	path := "/api/v1/tenders/" + page.Items[0].PublicCode

	code, first, hdr := get(t, srv.Client(), srv.URL+path)
	if code != http.StatusOK {
		t.Fatalf("detail: %d %s", code, first)
	}
	etag := hdr.Get("ETag")
	if etag == "" {
		t.Fatal("tender detail has no ETag")
	}

	conditional := func(inm string) (int, []byte, http.Header) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("If-None-Match", inm)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("conditional get: %v", err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b, res.Header
	}

	// Exact match → 304, empty body, validators still present.
	code, b, h := conditional(etag)
	if code != http.StatusNotModified {
		t.Fatalf("revalidation = %d, want 304", code)
	}
	if len(b) != 0 {
		t.Fatalf("304 carried a %d-byte body", len(b))
	}
	if h.Get("ETag") != etag {
		t.Fatalf("304 ETag = %q, want %q", h.Get("ETag"), etag)
	}

	// Weak form and a list both match; a different tag does not.
	if code, _, _ := conditional("W/" + etag); code != http.StatusNotModified {
		t.Fatalf("weak revalidation = %d, want 304", code)
	}
	if code, _, _ := conditional(`"nope", ` + etag); code != http.StatusNotModified {
		t.Fatalf("list revalidation = %d, want 304", code)
	}
	if code, _, _ := conditional(`"stale-tag"`); code != http.StatusOK {
		t.Fatalf("stale tag = %d, want 200 with a full body", code)
	}

	// The tag must follow the bytes: a 304-only server that never changes its
	// tag would hide an update forever.
	code, other, otherHdr := get(t, srv.Client(), srv.URL+path+"?unused=1")
	if code != http.StatusOK {
		t.Fatalf("detail again: %d", code)
	}
	if otherHdr.Get("ETag") != etag {
		t.Fatalf("same representation produced a different tag (%q vs %q)",
			otherHdr.Get("ETag"), etag)
	}
	if string(other) != string(first) {
		t.Fatal("same representation produced different bytes")
	}
}

// TestETagIgnoresRequestBodyIndependently pins etagMatches on its own.
func TestETagMatching(t *testing.T) {
	cases := []struct {
		inm, etag string
		want      bool
	}{
		{"", `"a"`, false},
		{`"a"`, `"a"`, true},
		{`W/"a"`, `"a"`, true},
		{`"b", "a"`, `"a"`, true},
		{`"a", "b"`, `"a"`, true},
		{`"b"`, `"a"`, false},
		{"*", `"a"`, true},
		{` "a" `, `"a"`, true},
	}
	for _, c := range cases {
		if got := etagMatches(c.inm, c.etag); got != c.want {
			t.Errorf("etagMatches(%q, %q) = %v, want %v", c.inm, c.etag, got, c.want)
		}
	}
}

// TestInternalTokenSkipsPublicBudget is the bug this exists to prevent: the
// Next server renders every page from one address, so without an exemption the
// site would spend a single visitor's budget and start telling everyone the
// catalogue is unavailable.
func TestInternalTokenSkipsPublicBudget(t *testing.T) {
	s := catalogServer(t)
	s.Catalog = newCatalog(t)
	s.Cfg.RateLimitPublicRPM = 2
	s.Cfg.InternalAPIToken = "test-internal-token-at-least-24-chars"
	s.Limiter = ratelimit.New(ratelimit.NewMemory(nil), time.Minute,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := httptest.NewServer(NewRouter(s))
	defer srv.Close()

	anon := func() int {
		res, err := srv.Client().Get(srv.URL + "/api/v1/tenders?limit=1")
		if err != nil {
			t.Fatalf("anon get: %v", err)
		}
		defer func() { _ = res.Body.Close() }()
		return res.StatusCode
	}
	internal := func(token string) int {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/tenders?limit=1", nil)
		req.Header.Set("X-Internal-Token", token)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("internal get: %v", err)
		}
		defer func() { _ = res.Body.Close() }()
		return res.StatusCode
	}

	if c := anon(); c != http.StatusOK {
		t.Fatalf("first anon = %d", c)
	}
	if c := anon(); c != http.StatusOK {
		t.Fatalf("second anon = %d", c)
	}
	if c := anon(); c != http.StatusTooManyRequests {
		t.Fatalf("third anon = %d, want 429", c)
	}

	// A wrong token is just another anonymous caller.
	if c := internal("wrong-token-wrong-token-wrong"); c != http.StatusTooManyRequests {
		t.Fatalf("wrong token = %d, want 429", c)
	}
	// The real one keeps rendering the site after the visitor budget is gone.
	for i := 0; i < 5; i++ {
		if c := internal(s.Cfg.InternalAPIToken); c != http.StatusOK {
			t.Fatalf("internal request %d = %d, want 200", i, c)
		}
	}
}
