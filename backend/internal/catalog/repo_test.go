package catalog

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func newRepo(t *testing.T) *Repo {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return New(pool)
}

// seed creates a small, self-contained fixture set so the tests do not depend
// on whatever the live pipeline happens to have ingested.
func seed(t *testing.T, r *Repo) (openID, closedID, auctionID, outOfScopeID string) {
	t.Helper()
	ctx := context.Background()
	pool := r.pool

	if _, err := pool.Exec(ctx, `DELETE FROM tenders WHERE title LIKE 'CAT %'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenders WHERE title LIKE 'CAT %'`) })

	var orgID, rdaOrgID, srcID, catID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM organizations WHERE name = 'Capital Development Authority'`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM organizations WHERE name = 'Rawalpindi Development Authority'`).Scan(&rdaOrgID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM tender_sources WHERE code = 'cda'`).Scan(&srcID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM tender_categories WHERE slug = 'goods-and-supplies'`).Scan(&catID); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	insert := func(title, notice, status, city string, inScope bool, closing *time.Time, cat *string) string {
		t.Helper()
		var id string
		err := pool.QueryRow(ctx, `
			INSERT INTO tenders (
				public_code, slug, title, organization_id, organization_city, primary_source_id,
				category_id, notice_type, procurement_type, status, status_source,
				publication_date, publication_precision, closing_date, closing_precision,
				original_source_url, is_published, in_v1_scope, content_hash,
				last_verified_at, first_seen_at
			) VALUES (
				'TR-' || lpad(nextval('tender_public_code_seq')::text, 6, '0'),
				lower(replace('CAT ' || $1 || ' ' || nextval('tender_public_code_seq')::text, ' ', '-')),
				$1, $2, $3::hq_city, $4, $5, $6::notice_type, 'goods',
				$7::tender_status, 'inferred_from_deadline',
				$8, 'date_only', $9, 'date_only',
				'https://example.test/cat', TRUE, $10, md5($1), now(), $11
			) RETURNING id::text`,
			title, pick(city, orgID, rdaOrgID), city, srcID, cat, notice, status, now.AddDate(0, 0, -3), closing, inScope, now).
			Scan(&id)
		if err != nil {
			t.Fatalf("insert fixture %q: %v", title, err)
		}
		return id
	}

	soon := now.Add(48 * time.Hour)
	later := now.Add(20 * 24 * time.Hour)
	past := now.Add(-5 * 24 * time.Hour)

	openID = insert("CAT Supply of Office Chairs", "tender", "closing_soon", "Islamabad", true, &soon, &catID)
	closedID = insert("CAT Construction of Boundary Wall", "tender", "closed", "Rawalpindi", true, &past, nil)
	auctionID = insert("CAT Open Auction of Vehicles", "auction", "open", "Islamabad", true, &later, nil)
	outOfScopeID = insert("CAT Supply of Water Pumps Lahore", "tender", "open", "Other", false, &later, &catID)
	insert("CAT Maintenance of Lifts", "tender", "open", "Islamabad", true, &later, nil)
	return
}

// pick returns the fixture organisation whose real HQ matches the city.
func pick(city, isb, rwp string) string {
	if city == "Rawalpindi" {
		return rwp
	}
	return isb
}

func TestListTendersHidesExcludedAndOutOfScope(t *testing.T) {
	r := newRepo(t)
	openID, _, auctionID, outOfScopeID := seed(t, r)

	page, err := r.ListTenders(context.Background(), Filter{Q: "CAT"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	ids := map[string]bool{}
	for _, it := range page.Items {
		ids[it.ID] = true
	}
	if !ids[openID] {
		t.Fatal("the in-scope open tender is missing from the list")
	}
	if ids[auctionID] {
		t.Fatal("an auction leaked into the public list")
	}
	if ids[outOfScopeID] {
		t.Fatal("an out-of-scope organisation leaked into the public list")
	}
	if page.Facets.Total != 3 {
		t.Fatalf("facets total = %d, want 3 in-scope non-excluded tenders", page.Facets.Total)
	}
	if page.Facets.ByCity["Islamabad"] == 0 || page.Facets.ByCity["Rawalpindi"] == 0 {
		t.Fatalf("facets by city = %v", page.Facets.ByCity)
	}
	if page.Facets.ByStatus["closing_soon"] != 1 {
		t.Fatalf("facets by status = %v", page.Facets.ByStatus)
	}
}

func TestFiltersAndSorts(t *testing.T) {
	r := newRepo(t)
	seed(t, r)
	ctx := context.Background()

	// hq_city filter
	p, err := r.ListTenders(ctx, Filter{Q: "CAT", HQCity: "Rawalpindi"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 1 || p.Items[0].Organization.HQCity != "Rawalpindi" {
		t.Fatalf("hq_city filter returned %d items", len(p.Items))
	}

	// category filter
	p, err = r.ListTenders(ctx, Filter{Q: "CAT", CategorySlug: "goods-and-supplies"})
	if err != nil {
		t.Fatal(err)
	}
	// Two fixtures carry the goods category, but one belongs to an out-of-scope
	// organisation, so the public list must return exactly one.
	if len(p.Items) != 1 {
		t.Fatalf("category filter returned %d items, want 1", len(p.Items))
	}

	// closing_soon sort must exclude rows without a deadline and be ascending
	p, err = r.ListTenders(ctx, Filter{Q: "CAT", Sort: SortClosingSoon})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) < 2 {
		t.Fatalf("closing_soon returned %d items", len(p.Items))
	}
	for i, it := range p.Items {
		if it.ClosingDate == nil {
			t.Fatalf("item %d has no closing date under closing_soon sort", i)
		}
		if i > 0 && p.Items[i-1].ClosingDate.After(*it.ClosingDate) {
			t.Fatalf("closing_soon is not ascending at %d", i)
		}
	}

	// status filter
	p, err = r.ListTenders(ctx, Filter{Q: "CAT", Status: "closed"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 1 || p.Items[0].Status != "closed" {
		t.Fatalf("status filter returned %d items", len(p.Items))
	}
}

func TestKeysetPaginationIsStable(t *testing.T) {
	r := newRepo(t)
	seed(t, r)
	ctx := context.Background()

	seen := map[string]bool{}
	var cursor *Cursor
	for i := 0; i < 5; i++ {
		p, err := r.ListTenders(ctx, Filter{Q: "CAT", Sort: SortClosingSoon, Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range p.Items {
			if seen[it.ID] {
				t.Fatalf("keyset pagination returned %s twice", it.PublicCode)
			}
			seen[it.ID] = true
		}
		if !p.HasMore {
			break
		}
		cursor = p.NextCursor
		if cursor == nil {
			t.Fatal("has_more without a next cursor")
		}
	}
	// Only two fixtures have a deadline that has not passed; the closed one is
	// archived and must not appear under a "closing soon" ordering.
	if len(seen) != 2 {
		t.Fatalf("walked %d tenders, expected 2", len(seen))
	}
}

func TestDetailIncludesSourcesAndHonoursVisibility(t *testing.T) {
	r := newRepo(t)
	openID, _, auctionID, outOfScopeID := seed(t, r)
	ctx := context.Background()

	var code string
	if err := r.pool.QueryRow(ctx, `SELECT public_code FROM tenders WHERE id = $1`, openID).Scan(&code); err != nil {
		t.Fatal(err)
	}

	d, err := r.GetTender(ctx, code)
	if err != nil {
		t.Fatalf("get by public code: %v", err)
	}
	if d.PublicCode != code || d.Title == "" {
		t.Fatalf("detail mismatch: %+v", d)
	}
	if d.Organization.HQCity == "" || d.SourceURL == "" {
		t.Fatal("detail must carry the HQ badge and the official source link")
	}

	// Slug must resolve to the same record.
	bySlug, err := r.GetTender(ctx, d.Slug)
	if err != nil || bySlug.ID != d.ID {
		t.Fatalf("slug lookup failed: %v", err)
	}

	for _, hidden := range []string{auctionID, outOfScopeID} {
		var hidCode string
		if err := r.pool.QueryRow(ctx, `SELECT public_code FROM tenders WHERE id = $1`, hidden).Scan(&hidCode); err != nil {
			t.Fatal(err)
		}
		if _, err := r.GetTender(ctx, hidCode); !errors.Is(err, ErrNotFound) {
			t.Fatalf("hidden tender %s was reachable (err=%v)", hidCode, err)
		}
	}

	if _, err := r.GetTender(ctx, "TR-999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown code err = %v, want ErrNotFound", err)
	}
}

func TestOrganizationsCategoriesSourcesAndStats(t *testing.T) {
	r := newRepo(t)
	seed(t, r)
	ctx := context.Background()

	orgs, total, err := r.ListOrganizations(ctx, "Islamabad", "", "", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(orgs) == 0 || total == 0 {
		t.Fatal("no V1 organisations returned")
	}
	for _, o := range orgs {
		if o.HQCity != "Islamabad" {
			t.Fatalf("hq_city filter leaked %s", o.HQCity)
		}
	}

	if _, err := r.GetOrganization(ctx, "capital-development-authority"); err != nil {
		t.Fatalf("get organisation: %v", err)
	}
	if _, err := r.GetOrganization(ctx, "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}

	cats, err := r.ListCategories(ctx)
	if err != nil || len(cats) == 0 {
		t.Fatalf("categories: %v (%d)", err, len(cats))
	}

	sources, err := r.ListSources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sources {
		if s.LegalReviewStatus != "approved" && s.LegalReviewStatus != "restricted_links_only" {
			t.Fatalf("source %s leaked with legal status %q", s.Code, s.LegalReviewStatus)
		}
	}

	stats, err := r.Stats(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total < 3 || stats.Open == 0 || stats.Sources == 0 {
		t.Fatalf("stats look wrong: %+v", stats)
	}
	if stats.Closing72h == 0 {
		t.Fatalf("expected a tender closing within 72h: %+v", stats)
	}
}

// searchSeed inserts a self-contained set for the search tests: every title is
// prefixed "SRCH" so other fixtures can never satisfy a query by accident.
func searchSeed(t *testing.T, r *Repo) {
	t.Helper()
	ctx := context.Background()
	pool := r.pool

	del := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenders WHERE title LIKE 'SRCH %'`)
	}
	del()
	t.Cleanup(del)

	var orgID, srcID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM organizations WHERE name = 'Capital Development Authority'`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM tender_sources WHERE code = 'cda'`).Scan(&srcID); err != nil {
		t.Fatal(err)
	}

	insert := func(title, reference, description string) string {
		t.Helper()
		var id string
		err := pool.QueryRow(ctx, `
			INSERT INTO tenders (
				slug, title, description, reference_number, organization_id, organization_city,
				primary_source_id, notice_type, procurement_type, status, status_source,
				publication_date, publication_precision, original_source_url,
				is_published, in_v1_scope, content_hash, last_verified_at, first_seen_at
			) VALUES (
				lower(replace('SRCH ' || $1 || ' ' || nextval('tender_public_code_seq')::text, ' ', '-')),
				$1, $2, $3, $4, 'Islamabad', $5, 'tender', 'goods', 'open', 'inferred_from_deadline',
				now() - interval '2 days', 'date_only', 'https://example.test/srch',
				TRUE, TRUE, md5($1), now(), now()
			) RETURNING id::text`, title, description, reference, orgID, srcID).Scan(&id)
		if err != nil {
			t.Fatalf("insert %q: %v", title, err)
		}
		return id
	}

	insert("SRCH Rehabilitation of Water Tank at Sector G-10", "CDA/SRCH/2026/001",
		"Cleaning and repair of the reservoir.")
	insert("SRCH Construction of Storm Drain Pipeline", "CDA/SRCH/2026/002",
		"Laying of a storm water drain along the service road.")
	insert("SRCH Supply of Office Stationery", "CDA/SRCH/2026/003",
		"Annual rate contract for paper and toner.")
	// "pipeline" appears here only in the description: the ranking test needs a
	// weaker match to lose to the title match.
	insert("SRCH Repair of Tube Well", "CDA/SRCH/2026/004",
		"Includes replacement of the pipeline and the pump house.")
}

func TestSearchMatchesTheWayPeopleType(t *testing.T) {
	r := newRepo(t)
	searchSeed(t, r)
	ctx := context.Background()

	cases := []struct {
		name, query string
		wantAtLeast int
		wantTitle   string // substring of the first result, when ordering matters
		relaxed     bool
	}{
		{name: "plural finds singular", query: "tanks", wantAtLeast: 1, wantTitle: "Water Tank"},
		{name: "partial word", query: "rehab", wantAtLeast: 1, wantTitle: "Rehabilitation"},
		{name: "two words, either order", query: "drain storm", wantAtLeast: 1, wantTitle: "Storm Drain"},
		{name: "punctuation in the notice", query: "sector g10", wantAtLeast: 1, wantTitle: "G-10"},
		{name: "punctuation in the query", query: "G-10", wantAtLeast: 1, wantTitle: "G-10"},
		{name: "full reference number", query: "CDA/SRCH/2026/002", wantAtLeast: 1, wantTitle: "Storm Drain"},
		{name: "flattened reference number", query: "cdasrch2026002", wantAtLeast: 1, wantTitle: "Storm Drain"},
		{name: "typo is forgiven", query: "rehabillitation", wantAtLeast: 1, wantTitle: "Rehabilitation", relaxed: true},
		{name: "typo in a common word", query: "statonery", wantAtLeast: 1, wantTitle: "Stationery", relaxed: true},
		{name: "nonsense stays empty", query: "zzzqqq", wantAtLeast: 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			page, err := r.ListTenders(ctx, Filter{Q: c.query, Limit: 20})
			if err != nil {
				t.Fatalf("search %q: %v", c.query, err)
			}
			if len(page.Items) < c.wantAtLeast {
				t.Fatalf("search %q returned %d results, want at least %d", c.query, len(page.Items), c.wantAtLeast)
			}
			if page.Relaxed != c.relaxed {
				t.Errorf("search %q relaxed = %v, want %v", c.query, page.Relaxed, c.relaxed)
			}
			if c.wantTitle != "" && !strings.Contains(page.Items[0].Title, c.wantTitle) {
				t.Errorf("search %q first result = %q, want it to contain %q",
					c.query, page.Items[0].Title, c.wantTitle)
			}
		})
	}
}

// TestSearchRanksTitleAboveDescription: relevance has to mean something, or
// the ordering is just "newest" wearing a hat.
func TestSearchRanksTitleAboveDescription(t *testing.T) {
	r := newRepo(t)
	searchSeed(t, r)
	ctx := context.Background()

	// "pipeline" is in one title and in another tender's description.
	page, err := r.ListTenders(ctx, Filter{Q: "pipeline", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) < 2 {
		t.Fatalf("expected both tenders, got %d", len(page.Items))
	}
	if !strings.Contains(page.Items[0].Title, "Pipeline") {
		t.Fatalf("title match ranked second: first is %q", page.Items[0].Title)
	}
}

// TestSearchRelaxedOnlyOnFirstPage keeps the expensive fallback from being
// re-run by a client that simply pages to the end of an empty result set.
func TestSearchRelaxedOnlyOnFirstPage(t *testing.T) {
	r := newRepo(t)
	searchSeed(t, r)
	ctx := context.Background()

	page, err := r.ListTenders(ctx, Filter{Q: "zzzqqq", Page: 3, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if page.Relaxed {
		t.Fatal("a later page triggered the relaxed search")
	}
	if len(page.Items) != 0 {
		t.Fatalf("nonsense query returned %d rows", len(page.Items))
	}
}

// TestSplitSearchQuery pins the tokenizer: it is the only place user text turns
// into tsquery syntax, so it must never emit an operator.
func TestSplitSearchQuery(t *testing.T) {
	cases := map[string]string{
		"water tank":      "water:* & tank:*",
		"WATER":           "water:*",
		"  water  tank  ": "water:* & tank:*",
		"a b":             "", // too short to be useful
		"!!!":             "", // nothing usable
		"water & tank":    "water:* & tank:*",
		"water:* | tank":  "water:* & tank:*", // operators are dropped, not obeyed
		// A single letter is not a term: the raw reference is matched with ILIKE
		// and the flattened form with the trigram index, so dropping "p" here
		// costs nothing and keeps noisy one-letter queries out of the tsquery.
		"P-25175/2026": "25175:* & 2026:*",
	}
	for in, want := range cases {
		if got := tsqueryFor(in); got != want {
			t.Errorf("tsqueryFor(%q) = %q, want %q", in, got, want)
		}
	}
}
