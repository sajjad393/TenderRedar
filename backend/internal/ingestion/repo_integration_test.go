package ingestion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tenderradar/backend/internal/sources"
)

// These tests exercise the real dedup + persistence path against a live
// PostgreSQL instance, because the tier logic is expressed in SQL and a mock
// would prove nothing.
func newTestStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping live dedup/persistence test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	// Clean slate for anything this test creates.
	if _, err := pool.Exec(context.Background(), `DELETE FROM tenders WHERE title LIKE 'TESTQ %'`); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenders WHERE title LIKE 'TESTQ %'`)
		// Reviews are keyed by source record, not by tender, so they survive the
		// cascade; remove ours explicitly.
		_, _ = pool.Exec(context.Background(), `DELETE FROM admin_reviews WHERE external_id IS NOT NULL AND tender_id IS NULL`)
	})
	return NewStore(pool), pool
}

func sourceIDByCode(t *testing.T, pool *pgxpool.Pool, code string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(),
		`SELECT id::text FROM tender_sources WHERE code = $1`, code).Scan(&id); err != nil {
		t.Fatalf("source %s: %v", code, err)
	}
	return id
}

func orgIDByName(t *testing.T, pool *pgxpool.Pool, name string) Organization {
	t.Helper()
	var o Organization
	if err := pool.QueryRow(context.Background(),
		`SELECT id::text, slug, headquarters_city::text FROM organizations WHERE name = $1`, name).
		Scan(&o.ID, &o.Slug, &o.City); err != nil {
		t.Fatalf("org %s: %v", name, err)
	}
	return o
}

func buildTender(org Organization, source, externalID, title, ref, closing string, pub time.Time) *Tender {
	raw := sources.RawTender{
		SourceCode:      source,
		ExternalID:      externalID,
		SourceURL:       "https://example.test/" + externalID,
		Title:           title,
		ReferenceNumber: ref,
		PublishedRaw:    "15 Dec, 2026",
		ClosingRaw:      closing,
		CategoryRaw:     "Services",
		FetchedAt:       pub,
	}
	tender, _ := Normalize(raw, org, pub)
	return tender
}

func TestUpsertLifecycle(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	org := orgIDByName(t, pool, "Capital Development Authority")
	src := sourceIDByCode(t, pool, "cda")
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	tender := buildTender(org, "cda", "T-4182", "TESTQ Provision of Security Guards", "CDA/TESTQ/2026/45", "21 Dec, 2026", now)

	first, err := store.UpsertTender(ctx, tender, src)
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if !first.Created {
		t.Fatal("first upsert should create the tender")
	}
	if first.MatchTier != NoMatch {
		t.Fatalf("tier = %s, want none for a brand-new record", first.MatchTier)
	}
	if first.PublicCode == "" || first.Slug == "" {
		t.Fatalf("public code/slug missing: %+v", first)
	}
	if first.Slug == "testq-provision-of-security-guards" {
		t.Fatal("slug must carry the public code suffix to avoid collisions")
	}

	// Identical re-fetch: tier 1 match, no new version.
	second, err := store.UpsertTender(ctx, tender, src)
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if second.Created || second.NewVersion {
		t.Fatalf("re-fetch must not create or version: %+v", second)
	}
	if second.MatchTier != TierSourceExternalID {
		t.Fatalf("tier = %s, want tier1", second.MatchTier)
	}
	if second.TenderID != first.TenderID {
		t.Fatal("re-fetch must resolve to the same tender")
	}

	// Changed deadline: new version, same tender.
	tender2 := buildTender(org, "cda", "T-4182", "TESTQ Provision of Security Guards", "CDA/TESTQ/2026/45", "28 Dec, 2026", now)
	third, err := store.UpsertTender(ctx, tender2, src)
	if err != nil {
		t.Fatalf("third upsert: %v", err)
	}
	if !third.NewVersion || third.TenderID != first.TenderID {
		t.Fatalf("changed deadline must bump a version on the same tender: %+v", third)
	}
	var version int
	var status string
	if err := pool.QueryRow(ctx, `SELECT current_version, status::text FROM tenders WHERE id = $1`, first.TenderID).
		Scan(&version, &status); err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Fatalf("current_version = %d, want 2", version)
	}
	var versionRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tender_versions WHERE tender_id = $1`, first.TenderID).
		Scan(&versionRows); err != nil {
		t.Fatal(err)
	}
	// Both versions are on record: v1 as first published, v2 after the
	// amendment. Keeping only the superseded one left the newest amendment
	// readable solely from the tenders row, so the history page could not show
	// what changed most recently.
	if versionRows != 2 {
		t.Fatalf("tender_versions rows = %d, want 2 (v1 as published, v2 after the change)", versionRows)
	}
	var changeRows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM tender_changes WHERE tender_id = $1 AND field_name = 'closing_date'`,
		first.TenderID).Scan(&changeRows); err != nil {
		t.Fatal(err)
	}
	if changeRows != 1 {
		t.Fatalf("closing_date change rows = %d, want 1", changeRows)
	}
	if status != string(StatusOpen) {
		t.Fatalf("status = %s, want open after the deadline moved out", status)
	}
}

func TestDedupTier2SameReferenceTwoSources(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	org := orgIDByName(t, pool, "National University of Sciences and Technology")
	cdaSrc := sourceIDByCode(t, pool, "cda")
	nustSrc := sourceIDByCode(t, pool, "nust")
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	a := buildTender(org, "cda", "A-1", "TESTQ Supply of Laboratory Equipment", "NUST/TESTQ/2026/77", "30 Dec, 2026", now)
	first, err := store.UpsertTender(ctx, a, cdaSrc)
	if err != nil {
		t.Fatal(err)
	}

	// Same reference published by another portal with different formatting and
	// a reworded title: tier 2 must catch it.
	b := buildTender(org, "nust", "B-1", "TESTQ Supply of Lab Equipment for Physics Dept", "nust testq 2026 77", "04 Jan, 2027", now)
	second, err := store.UpsertTender(ctx, b, nustSrc)
	if err != nil {
		t.Fatal(err)
	}
	if second.Created {
		t.Fatal("same reference + same org must not create a second tender")
	}
	if second.TenderID != first.TenderID {
		t.Fatalf("tier2 merged into a different tender: %s vs %s", second.TenderID, first.TenderID)
	}
	if second.MatchTier != TierNormalizedReference {
		t.Fatalf("tier = %s, want tier2", second.MatchTier)
	}

	var records int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tender_source_records WHERE tender_id = $1`, first.TenderID).
		Scan(&records); err != nil {
		t.Fatal(err)
	}
	if records != 2 {
		t.Fatalf("source records = %d, want 2 (one per portal, one tender)", records)
	}
}

func TestDedupTier3AutoMergeAndReviewBand(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	org := orgIDByName(t, pool, "Rawalpindi Development Authority")
	src := sourceIDByCode(t, pool, "rda")
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	a := buildTender(org, "rda", "R-1", "TESTQ Construction of Street Lights in Sector 3", "", "30 Dec, 2026", now)
	first, err := store.UpsertTender(ctx, a, src)
	if err != nil {
		t.Fatal(err)
	}

	// Same words, one filler word dropped, deadline one day apart: the token
	// sets are identical, so this auto-merges at >= 0.90.
	b := buildTender(org, "rda", "R-2", "TESTQ Construction of Street Lights Sector 3", "", "31 Dec, 2026", now)
	second, err := store.UpsertTender(ctx, b, src)
	if err != nil {
		t.Fatal(err)
	}
	if second.TenderID != first.TenderID {
		t.Fatalf("near-identical title not merged (tier=%s sim=%.2f)", second.MatchTier, second.TitleSim)
	}
	if second.MatchTier != TierTitleAndDeadline {
		t.Fatalf("tier = %s, want the title+deadline tier", second.MatchTier)
	}

	// 0.65–0.90: similar but not certain. The record must be stored AND a
	// duplicate_candidate review queued — never silently merged.
	c := buildTender(org, "rda", "R-3", "TESTQ Construction of Street Lights in Sector 3 Rawalpindi", "", "30 Dec, 2026", now)
	third, err := store.UpsertTender(ctx, c, src)
	if err != nil {
		t.Fatal(err)
	}
	if !third.Created {
		t.Fatal("the review-band record must still be stored")
	}
	if third.ReviewQueueID == "" {
		t.Fatalf("no review queued (tier=%s sim=%.2f) — weak matches must reach a human", third.MatchTier, third.TitleSim)
	}
	var reviewType, reviewStatus string
	if err := pool.QueryRow(ctx,
		`SELECT review_type::text, status::text FROM admin_reviews WHERE id = $1`, third.ReviewQueueID).
		Scan(&reviewType, &reviewStatus); err != nil {
		t.Fatal(err)
	}
	if reviewType != "duplicate_candidate" || reviewStatus != "open" {
		t.Fatalf("review = %s/%s", reviewType, reviewStatus)
	}

	// A genuinely different scope must not merge and must not queue either.
	d := buildTender(org, "rda", "R-4", "TESTQ Construction of Storm Water Drain in Sector 3", "", "30 Dec, 2026", now)
	fourth, err := store.UpsertTender(ctx, d, src)
	if err != nil {
		t.Fatal(err)
	}
	if !fourth.Created {
		t.Fatalf("unrelated tender was wrongly merged (tier=%s sim=%.2f)", fourth.MatchTier, fourth.TitleSim)
	}
	if fourth.ReviewQueueID != "" {
		t.Fatalf("unrelated tender queued for review (sim=%.2f) — that would drown the moderators", fourth.TitleSim)
	}
}

func TestResolveOrganization(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()

	org, err := store.ResolveOrganization(ctx, "Capital Development Authority")
	if err != nil {
		t.Fatalf("exact name: %v", err)
	}
	if org.City != "Islamabad" {
		t.Fatalf("city = %s", org.City)
	}

	// Case-insensitive.
	if _, err := store.ResolveOrganization(ctx, "capital development authority"); err != nil {
		t.Fatalf("case-insensitive lookup: %v", err)
	}

	// Close spelling: trigram fallback.
	if _, err := store.ResolveOrganization(ctx, "Capital Developement Authority"); err != nil {
		t.Fatalf("typo should still resolve via trigram: %v", err)
	}

	if _, err := store.ResolveOrganization(ctx, "Fictional Water Board of Atlantis"); !errors.Is(err, ErrNoOrganization) {
		t.Fatalf("err = %v, want ErrNoOrganization", err)
	}
}

func TestUpsertRejectsNothingAndScopesCorrectly(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	// An organisation outside Islamabad/Rawalpindi must land in the database
	// but flagged out of V1 scope (kept for V2, never shown in V1).
	org, err := store.ResolveOrganization(ctx, "Metropolitan Corporation Islamabad")
	if err != nil {
		t.Fatal(err)
	}
	src := sourceIDByCode(t, pool, "mci")
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	tender := buildTender(org, "mci", "M-1", "TESTQ Out of scope probe", "", "30 Dec, 2026", now)
	// Force the out-of-scope case regardless of seed data.
	tender.OrganizationCity = "Other"
	tender.InScope = InScope(tender.OrganizationCity, tender.ProjectLocation)

	res, err := store.UpsertTender(ctx, tender, src)
	if err != nil {
		t.Fatal(err)
	}
	var inScope bool
	if err := pool.QueryRow(ctx, `SELECT in_v1_scope FROM tenders WHERE id = $1`, res.TenderID).Scan(&inScope); err != nil {
		t.Fatal(err)
	}
	if inScope {
		t.Fatal("out-of-scope tender must be stored with in_v1_scope = false")
	}

	var reason string
	var conf float64
	if err := pool.QueryRow(ctx,
		`SELECT match_reason, match_confidence::float8 FROM tender_source_records WHERE tender_id = $1`,
		res.TenderID).Scan(&reason, &conf); err != nil {
		t.Fatal(err)
	}
	if reason == "" || conf != 1.0 {
		t.Fatalf("match_reason=%q confidence=%.2f, want a reason and 1.0", reason, conf)
	}
	fmt.Fprintln(os.Stderr, "match provenance:", reason, conf)
}

// TestFinishSyncLogMovesTheCircuitBreaker is a regression test for a silent bug:
// once the worker started opening a 'running' row and closing it with
// FinishSyncLog, the health counters were no longer updated at all, so a source
// that failed five times and then recovered stayed tripped forever.
func TestFinishSyncLogMovesTheCircuitBreaker(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()

	var sourceID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM tender_sources ORDER BY created_at LIMIT 1`).Scan(&sourceID); err != nil {
		t.Skipf("no sources: %v", err)
	}
	// Leave the source exactly as we found it.
	var failures int
	var lastFailure *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT consecutive_failures, last_failure_at FROM tender_sources WHERE id = $1`,
		sourceID).Scan(&failures, &lastFailure); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`UPDATE tender_sources SET consecutive_failures = $2, last_failure_at = $3 WHERE id = $1`,
			sourceID, failures, lastFailure)
	})

	// A failing run: the counter climbs and the breaker's clock is stamped.
	logID, err := store.StartSyncLog(ctx, sourceID, "sync", "test-worker")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := store.FinishSyncLog(ctx, logID, SyncLog{
		JobType: "sync", Status: "failed", Error: "portal refused the connection",
	}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	var gotFailures int
	var stamped bool
	if err := pool.QueryRow(ctx, `
		SELECT consecutive_failures, last_failure_at IS NOT NULL
		FROM tender_sources WHERE id = $1`, sourceID).Scan(&gotFailures, &stamped); err != nil {
		t.Fatal(err)
	}
	if gotFailures != failures+1 || !stamped {
		t.Fatalf("after a failure: failures=%d (want %d) stamped=%v", gotFailures, failures+1, stamped)
	}

	// A succeeding run clears both — this is what un-trips the breaker.
	logID, err = store.StartSyncLog(ctx, sourceID, "sync", "test-worker")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := store.FinishSyncLog(ctx, logID, SyncLog{JobType: "sync", Status: "success"}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT consecutive_failures, last_failure_at IS NOT NULL
		FROM tender_sources WHERE id = $1`, sourceID).Scan(&gotFailures, &stamped); err != nil {
		t.Fatal(err)
	}
	if gotFailures != 0 || stamped {
		t.Fatalf("after a success: failures=%d stamped=%v, want 0/false", gotFailures, stamped)
	}

	// And the row itself is closed, not left running.
	var status string
	var finished bool
	if err := pool.QueryRow(ctx, `
		SELECT status, finished_at IS NOT NULL FROM source_sync_logs WHERE id = $1`,
		logID).Scan(&status, &finished); err != nil {
		t.Fatal(err)
	}
	if status != "success" || !finished {
		t.Fatalf("row = %q finished=%v", status, finished)
	}
	_, _ = pool.Exec(ctx, `DELETE FROM source_sync_logs WHERE worker_id = 'test-worker'`)
}
