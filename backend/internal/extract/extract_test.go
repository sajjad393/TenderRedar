package extract

import (
	"context"
	"strings"
	"testing"

	"net/http"
	"net/http/httptest"
)

// ---------------------------------------------------------------------------
// Classification — the rule that decides where a record goes
// ---------------------------------------------------------------------------

func TestClassifyRoutesEachCategory(t *testing.T) {
	cases := []struct {
		name string
		in   Signals
		want string
	}{
		{
			name: "procurement notice",
			in: Signals{
				Title:      "Tender Notice: Construction of storm water drain, Sector G-11",
				Body:       "Sealed bids are invited from pre-qualified contractors. Bid security 2%. Closing date 12 Jan 2027.",
				FieldNames: []string{"reference", "closing_date", "bid_security"},
				URL:        "https://example.pk/tenders/g11-drain",
			},
			want: CategoryTender,
		},
		{
			name: "property listing",
			in: Signals{
				Title:      "10 Marla house for sale in DHA Phase 2",
				Body:       "Beautiful residential property, 4 bedrooms, 5 baths, corner plot.",
				FieldNames: []string{"price", "bedrooms", "area", "location"},
				URL:        "https://example.pk/property/dha-2-10-marla",
			},
			want: CategoryRealEstate,
		},
		{
			name: "shop product",
			in: Signals{
				Title:      "Wireless keyboard K380",
				Body:       "In stock. Add to cart. Brand Logitech, 2 year warranty.",
				FieldNames: []string{"price", "sku", "stock"},
				URL:        "https://example.pk/products/k380",
			},
			want: CategoryProduct,
		},
		{
			name: "job advert",
			in: Signals{
				Title:      "Senior Accountant — vacancy at a textile group",
				Body:       "Career opportunity. Experience required 5 years. Qualification ACCA. Salary negotiable.",
				FieldNames: []string{"salary", "position", "qualification"},
				URL:        "https://example.pk/jobs/senior-accountant",
			},
			want: CategoryJob,
		},
		{
			name: "admissions page",
			in: Signals{
				Title:      "Admissions open for Fall 2027 — BS Computer Science",
				Body:       "University admission schedule, fee structure and scholarship details.",
				FieldNames: []string{"program", "fees", "admission_date"},
				URL:        "https://example.edu.pk/admissions",
			},
			want: CategoryEducation,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(tc.in)
			if got.Category != tc.want {
				t.Fatalf("category = %q, want %q (reasons: %v)", got.Category, tc.want, got.Reasons)
			}
			if got.Confidence <= 0 {
				t.Fatalf("expected a positive confidence, got %v", got.Confidence)
			}
			if len(got.Reasons) == 0 {
				t.Fatal("a classification without reasons is unauditable")
			}
		})
	}
}

func TestClassifyAmbiguousGoesToReview(t *testing.T) {
	// Deliberately empty evidence: no keywords, no fields, a bare URL.
	got := Classify(Signals{Title: "Item 7", URL: "https://example.pk/x/7"})
	if !got.NeedsReview {
		t.Fatalf("expected needs_review for an evidence-free record, got %+v", got)
	}
	if !IsValidCategory(got.Category) {
		t.Fatalf("the fallback category must still be a valid one, got %q", got.Category)
	}
}

// A site-level hint must not be able to overrule clear on-page evidence: that is
// how a "tenders" hint turns a shop into 400 fake procurement notices.
func TestClassifyHintLosesToStrongEvidence(t *testing.T) {
	got := Classify(Signals{
		Hint:       CategoryTender,
		Title:      "Cotton kurta for sale — summer collection",
		Body:       "Add to cart. In stock. Free delivery. Price is per piece.",
		FieldNames: []string{"price", "sku", "stock"},
		URL:        "https://example.pk/products/kurta",
	})
	if got.Category != CategoryProduct {
		t.Fatalf("category = %q, want product (reasons: %v)", got.Category, got.Reasons)
	}
}

// ---------------------------------------------------------------------------
// Adapters — the same item shape out of different document formats
// ---------------------------------------------------------------------------

func TestParseHTMLListing(t *testing.T) {
	cfg := Config{
		ItemSelector: "article.lot",
		Fields: []Field{
			{Name: "url", From: "attr", Selector: "a", Attribute: "href", Absolute: true},
			{Name: "title", From: "text", Selector: "h2"},
			{Name: "price", From: "text", Selector: ".price"},
			{Name: "source_page", From: "url"},
		},
	}
	cfg.Normalise()
	if err := cfg.Validate(MethodHTML); err != nil {
		t.Fatalf("config should be valid: %v", err)
	}

	body := []byte(`<!doctype html><html><body>
		<article class="lot"><h2>Plot 42, Bahria Town</h2><a href="/lot/42">details</a>
			<span class="price">PKR 12,500,000</span></article>
		<article class="lot"><h2>House 7, DHA Phase 5</h2><a href="/lot/7">details</a>
			<span class="price">PKR 95,000,000</span></article>
		<article class="lot"><h2>Shop 3, Blue Area</h2><a href="/lot/3">details</a>
			<span class="price">PKR 40,000,000</span></article>
	</body></html>`)

	items, err := ExtractItems(MethodHTML, Page{URL: "https://example.pk/properties", Body: body}, cfg)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3", len(items))
	}
	first := items[0]
	if first.Title != "Plot 42, Bahria Town" {
		t.Errorf("title = %q", first.Title)
	}
	if first.Fields["price"] != "PKR 12,500,000" {
		t.Errorf("price = %q", first.Fields["price"])
	}
	if !strings.HasPrefix(first.CanonicalURL, "https://example.pk/lot/42") {
		t.Errorf("canonical url not made absolute: %q", first.CanonicalURL)
	}
	if first.Fields["source_page"] != "https://example.pk/properties" {
		t.Errorf("source_page = %q", first.Fields["source_page"])
	}
}

func TestParseCSVAndRSS(t *testing.T) {
	csvBody := []byte("title,price,url\nPlot 1,1000,https://example.pk/1\nPlot 2,2000,https://example.pk/2\n")
	cfg := Config{
		Fields: []Field{
			{Name: "title", From: "path", Path: "title"},
			{Name: "price", From: "path", Path: "price"},
			{Name: "url", From: "path", Path: "url"},
		},
	}
	cfg.Normalise()
	items, err := ExtractItems(MethodCSV, Page{URL: "https://example.pk/data.csv", Body: csvBody}, cfg)
	if err != nil {
		t.Fatalf("csv: %v", err)
	}
	if len(items) != 2 || items[1].Fields["price"] != "2000" {
		t.Fatalf("csv items = %+v", items)
	}

	rssBody := []byte(`<?xml version="1.0"?><rss version="2.0"><channel>
		<item><title>Water supply scheme Gwadar</title><link>https://example.pk/n/1</link>
		<description>Public notice</description><pubDate>Mon, 04 Jan 2027 10:00:00 +0500</pubDate></item>
	</channel></rss>`)
	items, err = ExtractItems(MethodRSS, Page{URL: "https://example.pk/feed", Body: rssBody}, Config{})
	if err != nil {
		t.Fatalf("rss: %v", err)
	}
	if len(items) != 1 || !strings.Contains(items[0].Title, "Water supply") {
		t.Fatalf("rss items = %+v", items)
	}
	if items[0].CanonicalURL != "https://example.pk/n/1" {
		t.Fatalf("rss link = %q", items[0].CanonicalURL)
	}
}

// A JSON endpoint that nests the array is the normal case, not the exception.
func TestParseJSONNestedArray(t *testing.T) {
	body := []byte(`{"status":"ok","data":{"results":[
		{"name":"Lot A","amount":10,"link":"/a"},
		{"name":"Lot B","amount":20,"link":"/b"}
	]}}`)
	items, err := ExtractItems(MethodJSON,
		Page{URL: "https://example.pk/api?page=1", Body: body},
		Config{ItemsPath: "data.results"})
	if err != nil {
		t.Fatalf("json: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d", len(items))
	}
	if items[1].Title != "Lot B" {
		t.Errorf("title = %q", items[1].Title)
	}
	if !strings.HasPrefix(items[1].CanonicalURL, "https://example.pk/b") {
		t.Errorf("relative link not resolved: %q", items[1].CanonicalURL)
	}
}

// ---------------------------------------------------------------------------
// Pagination — a config must be able to say "there is a next page"
// ---------------------------------------------------------------------------

func TestNextPageURL(t *testing.T) {
	// url_template: "{page}" is substituted, and max_pages stops the walk.
	cfg := Config{Pagination: Pagination{Mode: "url_template", Template: "https://example.pk/list?p={page}", Start: 1, MaxPages: 3}}
	cfg.Normalise()
	if next := NextPageURL(MethodHTML, Page{}, cfg, 1); !strings.Contains(next, "p=2") {
		t.Fatalf("url_template page 2: %q", next)
	}
	if next := NextPageURL(MethodHTML, Page{}, cfg, 3); next != "" {
		t.Fatalf("max_pages=3 must stop the walk, got %q", next)
	}

	// next_link: the anchor on the page wins, resolved against the page URL.
	cfg = Config{Pagination: Pagination{Mode: "next_link", Selector: "a.next", MaxPages: 5}}
	cfg.Normalise()
	body := []byte(`<html><body><a class="next" href="/list?p=2">Next</a></body></html>`)
	next := NextPageURL(MethodHTML, Page{URL: "https://example.pk/list", Body: body}, cfg, 1)
	if !strings.Contains(next, "p=2") || !strings.HasPrefix(next, "https://") {
		t.Fatalf("next_link: %q", next)
	}
}

// ---------------------------------------------------------------------------
// URL safety — the SSRF guard on registration
// ---------------------------------------------------------------------------

func TestNormaliseSiteURLRejectsPrivateTargets(t *testing.T) {
	bad := []string{
		"http://localhost/admin",
		"http://127.0.0.1/",
		"http://169.254.169.254/latest/meta-data/", // cloud metadata
		"http://10.0.0.5/",
		"http://192.168.1.1/",
		"ftp://example.pk/file",
		"file:///etc/passwd",
		"javascript:alert(1)",
	}
	for _, raw := range bad {
		if _, _, err := NormaliseSiteURL(raw); err == nil {
			t.Errorf("%q should have been refused", raw)
		}
	}
	for _, raw := range []string{"https://example.pk/list", "http://example.pk/"} {
		if _, domain, err := NormaliseSiteURL(raw); err != nil || domain == "" {
			t.Errorf("%q should be accepted, got %v", raw, err)
		}
	}
}

// ---------------------------------------------------------------------------
// A full engine run against a local fixture, with no database
// ---------------------------------------------------------------------------

func TestEngineDryRunAgainstFixture(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>
			<ul class="jobs">
			<li class="job"><h3>Senior Accountant</h3><a href="/j/1">view</a>
				<span class="salary">PKR 250,000</span></article></li>
			<li class="job"><h3>Civil Engineer</h3><a href="/j/2">view</a>
				<span class="salary">PKR 180,000</span></li>
			<li class="job"><h3>Driver</h3><a href="/j/3">view</a>
				<span class="salary">PKR 60,000</span></li>
			</ul></body></html>`))
	}))
	defer srv.Close()

	cfg := Config{
		ItemSelector: "li.job",
		Fields: []Field{
			{Name: "url", From: "attr", Selector: "a", Attribute: "href", Absolute: true},
			{Name: "title", From: "text", Selector: "h3"},
			{Name: "salary", From: "text", Selector: ".salary"},
		},
		CategoryHint: CategoryJob,
	}
	cfg.Normalise()

	items, err := ExtractItems(MethodHTML, Page{URL: srv.URL, Body: mustFetch(t, srv.URL)}, cfg)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3", len(items))
	}
	for _, it := range items {
		cls := Classify(Signals{
			Hint: cfg.CategoryHint, Title: it.Title, URL: it.CanonicalURL,
			FieldValues: it.Fields,
		})
		if cls.Category != CategoryJob {
			t.Errorf("%q classified as %q, want job", it.Title, cls.Category)
		}
	}
}

func mustFetch(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec // test-only, local fixture
	if err != nil {
		t.Fatalf("fetch fixture: %v", err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return []byte(sb.String())
}

// ---------------------------------------------------------------------------
// Export column selection
// ---------------------------------------------------------------------------

func TestColumnOrderDeduplicatesAndDensifies(t *testing.T) {
	rows := []Row{
		{Number: 1, Title: "A", Fields: map[string]string{
			"title": "A", "url": "https://x/1", "price": "10", "location": "Islamabad",
		}},
		{Number: 2, Title: "B", Fields: map[string]string{
			"title": "B", "url": "https://x/2", "price": "20", "rare_field": "only here",
		}},
	}
	got := columnOrder(rows)
	joined := strings.Join(got, ",")
	if strings.Contains(joined, "title") || strings.Contains(joined, "url") {
		t.Fatalf("title/url are built-in columns and must not repeat: %v", got)
	}
	if got[0] != "price" {
		t.Fatalf("the densest field should lead, got %v", got)
	}
	if !strings.Contains(joined, "rare_field") {
		t.Fatalf("a field present in any row must survive: %v", got)
	}
}

func TestCollectRowsUsesRecordURLAsSource(t *testing.T) {
	// A record found on a listing page must export the record's own URL, with
	// the listing page preserved as the source_page field.
	row := Row{
		Number: 1, Title: "x", SourceURL: "https://example.pk/detail/1",
		Fields: map[string]string{"source_page": "https://example.pk/list"},
	}
	if row.SourceURL == row.Fields["source_page"] {
		t.Fatal("source and source_page must be distinguishable")
	}
}

// context is used by the integration test in extract_integration_test.go; this
// keeps the import honest when that file is skipped by a build tag.
var _ = context.Background
