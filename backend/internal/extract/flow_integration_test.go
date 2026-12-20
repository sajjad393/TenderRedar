package extract_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/admin"
	. "github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/pipeline"
)

// This file exercises the whole path with a throwaway database:
//
//	fixture page → engine → web_records (category tender)
//	  → tender router → admin_reviews (classification_review)
//	  → operator promotion → tenders (public code, de-duplicated)
//
// It is skipped unless TEST_DATABASE_URL is set, which ./scripts/test_db.sh
// does. Nothing here reaches the network: the fetcher is a stub, so the test is
// about our own code, not somebody else's server.

type staticFetcher map[string]Page

func (s staticFetcher) Fetch(_ context.Context, _ string, rawURL, _ string, _ FetchOptions) (Page, error) {
	if p, ok := s[rawURL]; ok {
		return p, nil
	}
	return Page{}, fmt.Errorf("no fixture for %s", rawURL)
}

func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping extraction integration test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestTenderFlowFromExtractionToDirectory(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	suffix := time.Now().UnixNano()

	// --- fixtures -----------------------------------------------------------
	var ownerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name, role, email_verified_at)
		VALUES ($1, 'x', 'Extraction Test Owner', 'user', now())
		RETURNING id::text`, fmt.Sprintf("extract-owner-%d@example.test", suffix)).Scan(&ownerID); err != nil {
		t.Fatalf("insert owner: %v", err)
	}
	var orgID, orgSlug string
	orgSlug = fmt.Sprintf("extract-org-%d", suffix)
	orgName := "Extraction Test Authority " + fmt.Sprint(suffix)
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug, organization_type, headquarters_city, v1_approved)
		VALUES ($1, $2, 'authority', 'Islamabad', TRUE) RETURNING id::text`,
		orgName, orgSlug).Scan(&orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM tender_versions WHERE tender_id IN (SELECT id FROM tenders WHERE organization_id = $1)`, orgID)
		_, _ = pool.Exec(c, `UPDATE tenders SET merged_into_id = NULL WHERE organization_id = $1`, orgID)
		_, _ = pool.Exec(c, `DELETE FROM tenders WHERE organization_id = $1`, orgID)
		_, _ = pool.Exec(c, `DELETE FROM web_record_changes WHERE record_id IN (SELECT r.id FROM web_records r JOIN web_sites s ON s.id = r.site_id WHERE s.owner_id = $1)`, ownerID)
		_, _ = pool.Exec(c, `DELETE FROM web_records WHERE site_id IN (SELECT id FROM web_sites WHERE owner_id = $1)`, ownerID)
		_, _ = pool.Exec(c, `DELETE FROM web_jobs WHERE site_id IN (SELECT id FROM web_sites WHERE owner_id = $1)`, ownerID)
		_, _ = pool.Exec(c, `DELETE FROM web_site_targets WHERE site_id IN (SELECT id FROM web_sites WHERE owner_id = $1)`, ownerID)
		_, _ = pool.Exec(c, `DELETE FROM web_sites WHERE owner_id = $1`, ownerID)
		_, _ = pool.Exec(c, `DELETE FROM admin_reviews WHERE payload->>'organization_raw' = $1`, orgName)
		_, _ = pool.Exec(c, `DELETE FROM tender_sources WHERE code LIKE 'web_%' AND name LIKE '%extract-test-%'`)
		_, _ = pool.Exec(c, `DELETE FROM users WHERE id = $1`, ownerID)
		_, _ = pool.Exec(c, `DELETE FROM organizations WHERE id = $1`, orgID)
	})

	// --- a site and an approved configuration --------------------------------
	const domain = "fixture-tenders.example"
	var siteID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO web_sites (owner_id, name, base_url, domain, category_hint, status, next_run_at)
		VALUES ($1, $2, $3, $4, 'tender', 'active', now()) RETURNING id::text`,
		ownerID, "extract-test-tenders", "https://"+domain+"/", domain).Scan(&siteID); err != nil {
		t.Fatalf("insert site: %v", err)
	}

	cfg := Config{
		ItemSelector: "article.tender",
		Fields: []Field{
			{Name: "url", From: "attr", Selector: "a.detail", Attribute: "href", Absolute: true},
			{Name: "title", From: "text", Selector: "h3"},
			{Name: "organization", From: "text", Selector: ".issuer"},
			{Name: "reference", From: "text", Selector: ".ref"},
			{Name: "closing_date", From: "text", Selector: ".closing"},
			{Name: "description", From: "text", Selector: ".summary"},
		},
		CanonicalField: "url",
		TitleField:     "title",
		CategoryHint:   "tender",
	}
	cfg.Normalise()

	var targetID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO web_site_targets (site_id, label, url, method, config, config_version, is_active, approved_at)
		VALUES ($1, 'Tender listing', $2, 'html', $3::jsonb, 1, TRUE, now()) RETURNING id::text`,
		siteID, "https://"+domain+"/tenders", mustJSON(t, cfg)).Scan(&targetID); err != nil {
		t.Fatalf("insert target: %v", err)
	}

	page := Page{
		URL:         "https://" + domain + "/tenders",
		ContentType: "text/html; charset=utf-8",
		Status:      200,
		FetchedAt:   time.Now().UTC(),
		Body: []byte(`<html><body>
			<article class="tender">
				<h3>Tender for construction of a 3 km road in Sector I-14</h3>
				<a class="detail" href="/tenders/1">details</a>
				<span class="issuer">` + orgName + `</span>
				<span class="ref">CDA-2027-001</span>
				<span class="closing">15 February 2027</span>
				<p class="summary">Sealed bids are invited from contractors registered with PEC. Bid security 2%.</p>
			</article>
			<article class="tender">
				<h3>Supply of transformers for street lighting</h3>
				<a class="detail" href="/tenders/2">details</a>
				<span class="issuer">` + orgName + `</span>
				<span class="ref">CDA-2027-002</span>
				<span class="closing">22 February 2027</span>
				<p class="summary">Bid documents available on request. Corrigendum will be issued if required.</p>
			</article>
			<article class="tender">
				<h3>Tender for maintenance of municipal parks</h3>
				<a class="detail" href="/tenders/3">details</a>
				<span class="issuer">Some Unregistered Contractor Guild</span>
				<span class="ref">CDA-2027-003</span>
				<span class="closing">1 March 2027</span>
				<p class="summary">Landscaping and horticulture works for the fiscal year.</p>
			</article>
		</body></html>`),
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := NewStore(pool)
	router := pipeline.NewExtractTenderRouter(ingestion.NewStore(pool), pool, logger)
	engine := NewEngine(store, staticFetcher{page.URL: page}, router, logger)

	site, err := store.GetSiteAny(ctx, siteID)
	if err != nil {
		t.Fatalf("load site: %v", err)
	}
	target, err := store.GetTargetByID(ctx, targetID)
	if err != nil {
		t.Fatalf("load target: %v", err)
	}

	res, err := engine.Run(ctx, site, target, RunOptions{Logger: logger})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Seen != 3 || res.Created != 3 {
		t.Fatalf("seen=%d created=%d, want 3/3 (%+v)", res.Seen, res.Created, res)
	}

	// --- the records are stored and classified ------------------------------
	recs, total, err := store.ListRecords(ctx, RecordFilter{OwnerID: ownerID, SiteID: siteID, Page: 1, PageSize: 25})
	if err != nil {
		t.Fatalf("list records: %v", err)
	}
	if total != 3 {
		t.Fatalf("records = %d, want 3", total)
	}
	for _, r := range recs {
		if r.Category != CategoryTender {
			t.Errorf("record %q classified as %q, want tender", r.Title, r.Category)
		}
		if r.TenderID != nil {
			t.Errorf("a website record must never write to tenders directly (record %q)", r.Title)
		}
	}

	// --- the router asked for a human decision ------------------------------
	var reviews int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM admin_reviews
		WHERE review_type = 'classification_review' AND status = 'open'
		  AND payload->>'organization_raw' = $1`, orgName).Scan(&reviews); err != nil {
		t.Fatalf("count reviews: %v", err)
	}
	if reviews != 2 {
		t.Fatalf("expected 2 classification reviews (the third issuer is unknown), got %d", reviews)
	}
	var unknown int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM admin_reviews
		WHERE review_type = 'unknown_organization' AND status = 'open'
		  AND payload->>'organization_raw' = 'Some Unregistered Contractor Guild'`).Scan(&unknown); err != nil {
		t.Fatalf("count unknown-org reviews: %v", err)
	}
	if unknown != 1 {
		t.Fatalf("an unknown issuer must raise its own review, got %d", unknown)
	}

	// --- an operator promotes one record ------------------------------------
	var recordID string
	for _, r := range recs {
		if strings.Contains(r.Title, "Sector I-14") {
			recordID = r.ID
		}
	}
	if recordID == "" {
		t.Fatal("fixture record not found")
	}

	repo := admin.New(pool)
	actor := admin.AuditEntry{ActorID: ownerID, IPAddress: "127.0.0.1"}
	promotion, err := repo.PromoteRecord(ctx, recordID, actor)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if promotion.PublicCode == "" || promotion.TenderID == "" {
		t.Fatalf("promotion returned %+v", promotion)
	}
	if !promotion.Created {
		t.Errorf("first promotion should create the tender, got created=%v", promotion.Created)
	}

	// The record is linked, the review is resolved, and the tender exists with
	// a real public code in the directory.
	var linked *string
	var status string
	if err := pool.QueryRow(ctx, `SELECT tender_id::text, status::text FROM web_records WHERE id = $1::uuid`, recordID).
		Scan(&linked, &status); err != nil {
		t.Fatalf("reload record: %v", err)
	}
	if linked == nil || *linked != promotion.TenderID {
		t.Fatalf("record tender_id = %v, want %s", linked, promotion.TenderID)
	}
	if status != "published" {
		t.Errorf("record status = %q, want published", status)
	}
	var tenderCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM tenders WHERE organization_id = $1 AND merged_into_id IS NULL`, orgID).Scan(&tenderCount); err != nil {
		t.Fatalf("count tenders: %v", err)
	}
	if tenderCount != 1 {
		t.Fatalf("tenders = %d, want 1", tenderCount)
	}
	var resolved int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM admin_reviews
		WHERE review_type = 'classification_review' AND status = 'resolved'
		  AND payload->>'source_url' = (SELECT canonical_url FROM web_records WHERE id = $1::uuid)`,
		recordID).Scan(&resolved); err != nil {
		t.Fatalf("count resolved reviews: %v", err)
	}
	if resolved == 0 {
		t.Error("promotion must resolve the review it answers")
	}

	// Promoting the same record again must de-duplicate, not duplicate.
	again, err := repo.PromoteRecord(ctx, recordID, actor)
	if err != nil {
		t.Fatalf("re-promote: %v", err)
	}
	if again.Created {
		t.Error("second promotion created a second tender")
	}
	if again.PublicCode != promotion.PublicCode {
		t.Errorf("second promotion produced %q, want the same tender %q", again.PublicCode, promotion.PublicCode)
	}

	// --- saving the same page again is idempotent ---------------------------
	res2, err := engine.Run(ctx, site, target, RunOptions{Logger: logger})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if res2.Created != 0 {
		t.Errorf("a re-run created %d new records; unchanged rows must update, not duplicate", res2.Created)
	}
	if res2.Skipped < 3 {
		t.Errorf("expected the 3 records to be recognised as unchanged, got %d skipped (%+v)", res2.Skipped, res2)
	}

	// --- promotion refuses an issuer that is not in the directory -----------
	var unknownRecordID string
	for _, r := range recs {
		if strings.Contains(r.Title, "municipal parks") {
			unknownRecordID = r.ID
		}
	}
	if _, err := repo.PromoteRecord(ctx, unknownRecordID, actor); !errors.Is(err, admin.ErrInvalid) {
		t.Fatalf("promoting an unknown issuer should be refused, got %v", err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := jsonMarshal(v)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	return string(b)
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
