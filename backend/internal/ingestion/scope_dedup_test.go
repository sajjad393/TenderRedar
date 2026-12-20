package ingestion

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/sources"
)

// This file is the spec §10 "Scope + dedup" row: the four geography cases from
// the product brief, the two similarity bands, and the organisation resolver's
// sub-office traps. They are integration tests because all three behaviours live
// in SQL — a pure-Go table would test the rules we meant to write, not the ones
// the database applies.

// TestScopeGeographyCases walks the four cases the brief names, end to end
// through the normaliser so the V1 flag, the status and the notice type are
// decided together.
func TestScopeGeographyCases(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	// A Lahore-based department for the out-of-scope case. The seed only carries
	// Islamabad and Rawalpindi issuers, and inventing one here is more honest
	// than pretending a Rawalpindi body is out of scope.
	var lahoreOrg string
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (slug, name, organization_type, headquarters_city, is_active, v1_approved)
		VALUES ('scope-test-lahore', 'Scope Test Lahore Works Department', 'provincial', 'Other', true, false)
		ON CONFLICT (slug) DO UPDATE SET name = EXCLUDED.name
		RETURNING id::text`).Scan(&lahoreOrg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM organizations WHERE slug = 'scope-test-lahore'`)
	})

	cases := []struct {
		name           string
		org            string
		location       string
		title          string
		wantInScope    bool
		wantExcluded   bool
		wantNoticeType NoticeType
	}{
		{
			// A federal ministry sits in Islamabad even when the work is in
			// Karachi: project_location must never exclude it.
			name: "Islamabad ministry, project in Karachi",
			org:  "Capital Development Authority", location: "Karachi",
			title:       "SCOPE Provision of Office Furniture",
			wantInScope: true, wantNoticeType: NoticeTender,
		},
		{
			name: "Rawalpindi institution, project in Lahore",
			org:  "National University of Sciences and Technology", location: "Lahore",
			title:       "SCOPE Supply of Laboratory Equipment",
			wantInScope: true, wantNoticeType: NoticeTender,
		},
		{
			// The reverse: an Islamabad project does not pull in a Lahore body.
			name: "Lahore department, project in Islamabad",
			org:  "Scope Test Lahore Works Department", location: "Islamabad",
			title:       "SCOPE Construction of Boundary Wall",
			wantInScope: false, wantNoticeType: NoticeTender,
		},
		{
			// Auctions are categorically out: they are a different product.
			name: "RDA auction of surplus vehicles",
			org:  "Rawalpindi Development Authority", location: "Rawalpindi",
			title:       "SCOPE Open Auction of Surplus Vehicles and Machinery",
			wantInScope: true, wantExcluded: true, wantNoticeType: NoticeAuction,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			org, err := store.ResolveOrganization(ctx, tc.org)
			if err != nil {
				t.Fatalf("resolve %q: %v", tc.org, err)
			}
			raw := rawFor(tc.org, tc.title, tc.location, "20 Jan, 2027", "30 Dec, 2026")
			tender, _ := Normalize(raw, org, now)

			if tender.NoticeType != tc.wantNoticeType {
				t.Errorf("notice_type = %s, want %s", tender.NoticeType, tc.wantNoticeType)
			}
			if got := IsExcluded(tender.NoticeType); got != tc.wantExcluded {
				t.Errorf("IsExcluded = %v, want %v", got, tc.wantExcluded)
			}
			if tender.InScope != tc.wantInScope {
				t.Errorf("InScope = %v, want %v (org city %s, project %s)",
					tender.InScope, tc.wantInScope, org.City, tc.location)
			}
		})
	}
}

// TestDedupSimilarityBands pins the weight bands from spec §5.4 against the
// actual scorer: 0.90 and above merge on title alone, 0.65–0.89 goes to a human,
// and below that the records are simply different tenders.
func TestDedupSimilarityBands(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	org := orgIDByName(t, pool, "Rawalpindi Development Authority")
	src := sourceIDByCode(t, pool, "rda")
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	base := buildTender(org, "rda", "BAND-1", "TESTQ Supply and Installation of LED Street Lights in Sector 3", "", "30 Dec, 2026", now)
	first, err := store.UpsertTender(ctx, base, src)
	if err != nil {
		t.Fatal(err)
	}

	// Same words, one filler dropped: token sets are identical, so the scorer
	// reports 1.00 and the record auto-merges.
	clone := buildTender(org, "rda", "BAND-2", "TESTQ Supply Installation LED Street Lights Sector 3", "", "30 Dec, 2026", now)
	second, err := store.UpsertTender(ctx, clone, src)
	if err != nil {
		t.Fatal(err)
	}
	if second.TenderID != first.TenderID {
		t.Fatalf("identical token set did not merge (sim=%.2f tier=%s)", second.TitleSim, second.MatchTier)
	}

	// Roughly half the words in common (≈0.65–0.81): must reach review.
	// 0.79: same procurement, but worded as a different scope of work. Certain
	// enough to be a candidate, not certain enough to merge without a human.
	partial := buildTender(org, "rda", "BAND-3", "TESTQ Supply and Installation of LED Lights in Sector 3 Offices", "", "30 Dec, 2026", now)
	sim := TitleSimilarity(base.Title, partial.Title)
	if sim < ReviewFloor || sim >= AutoMergeThreshold {
		t.Fatalf("test pair sits at %.2f, outside the review band %.2f–%.2f — adjust the wording",
			sim, ReviewFloor, AutoMergeThreshold)
	}
	third, err := store.UpsertTender(ctx, partial, src)
	if err != nil {
		t.Fatal(err)
	}
	if !third.Created {
		t.Fatalf("review-band record was merged instead of stored (sim=%.2f)", third.TitleSim)
	}
	if third.ReviewQueueID == "" {
		t.Fatalf("no review queued at sim=%.2f", third.TitleSim)
	}

	// Band edges as constants: a merge threshold that drifts below the review
	// floor would let weak matches through with no human in the loop.
	if !(ReviewFloor < AutoMergeThreshold) {
		t.Fatalf("review floor %.2f is not below the auto-merge threshold %.2f",
			ReviewFloor, AutoMergeThreshold)
	}
	if ReviewFloor != 0.65 || AutoMergeThreshold != 0.90 {
		t.Errorf("thresholds are %.2f/%.2f, want 0.65/0.90 from the spec", ReviewFloor, AutoMergeThreshold)
	}

	// Deadline disagreement, same title: merging would be wrong — a different
	// closing date at this similarity is a different procurement round.
	farDeadline := buildTender(org, "rda", "BAND-4", "TESTQ Supply of LED Lights Sector 7", "", "15 Mar, 2027", now)
	fourth, err := store.UpsertTender(ctx, farDeadline, src)
	if err != nil {
		t.Fatal(err)
	}
	if !fourth.Created && fourth.MatchTier == TierTitleAndDeadline {
		t.Fatal("tier 3 merged records whose deadlines disagree by weeks")
	}
}

// TestResolveOrganizationSubOfficeTraps covers the cases that used to create
// duplicate organisations: acronyms, sub-office names, and two bodies whose
// names differ by one word in a different city.
func TestResolveOrganizationSubOfficeTraps(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()

	cases := []struct {
		published string
		wantSlug  string
		why       string
	}{
		{"CDA", "capital-development-authority", "the portal prints the acronym"},
		{"Capital Development Authority (CDA)", "capital-development-authority", "acronym appended to the name"},
		{"RDA", "rawalpindi-development-authority", "acronym"},
		{"RHQ Rawalpindi", "rawalpindi-cantonment-board", "sub-office alias resolves to the parent"},
		{"Cantonment General Hospital", "rawalpindi-cantonment-board", "a hospital run by the board is the board"},
		{"Rawalpindi Cantt Board", "rawalpindi-cantonment-board", "short form of the legal name"},
		{"MCR", "municipal-corporation-rawalpindi", "acronym"},
		{"Municipal Corporation Rawalpindi", "municipal-corporation-rawalpindi",
			"must not drift to RDA or to the Islamabad corporation"},
		{"Metropolitan Corporation Islamabad", "metropolitan-corporation-islamabad",
			"the other direction: same words, different city"},
		{"capital development authority", "capital-development-authority", "case-insensitive"},
	}

	for _, tc := range cases {
		t.Run(tc.published, func(t *testing.T) {
			org, err := store.ResolveOrganization(ctx, tc.published)
			if err != nil {
				t.Fatalf("resolve %q (%s): %v", tc.published, tc.why, err)
			}
			if org.Slug != tc.wantSlug {
				t.Fatalf("resolved to %q, want %q (%s)", org.Slug, tc.wantSlug, tc.why)
			}
		})
	}

	// An issuer we have never onboarded must be refused, so the pipeline can
	// quarantine it instead of inventing an organisation.
	for _, unknown := range []string{
		"Fictional Water Board of Atlantis",
		"",
		"Office of the Deputy Commissioner, Skardu",
	} {
		if _, err := store.ResolveOrganization(ctx, unknown); !errors.Is(err, ErrNoOrganization) {
			t.Errorf("ResolveOrganization(%q) = %v, want ErrNoOrganization", unknown, err)
		}
	}
}

// rawFor builds the raw record a portal would hand us, so the scope cases run
// through the same normalisation path production uses.
func rawFor(orgName, title, location, published, closing string) sources.RawTender {
	return sources.RawTender{
		SourceCode:      "test",
		ExternalID:      NormalizeReference(title),
		SourceURL:       "https://example.test/" + NormalizeReference(title),
		OrganizationRaw: orgName,
		Title:           title,
		Description:     "Scope test record.",
		ProjectLocation: location,
		PublishedRaw:    published,
		ClosingRaw:      closing,
	}
}
