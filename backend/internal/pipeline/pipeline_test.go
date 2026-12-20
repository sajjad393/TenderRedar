package pipeline

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/sources"
)

// stubSource stands in for a connector so the pipeline can be tested without
// the network. It deliberately returns a bad record of each kind.
type stubSource struct {
	rows []sources.RawTender
	err  error
}

func (s *stubSource) Code() string { return "stub" }
func (s *stubSource) Name() string { return "Stub portal" }
func (s *stubSource) Fetch(context.Context, time.Time) ([]sources.RawTender, error) {
	return s.rows, s.err
}
func (s *stubSource) FetchDetails(context.Context, string) (*sources.RawTender, error) {
	return nil, errors.New("not implemented")
}
func (s *stubSource) HealthCheck(context.Context) error { return s.err }

func testRunner(t *testing.T) (*Runner, *pgxpool.Pool, string) {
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
	mustExec(t, pool, `DELETE FROM tenders WHERE title LIKE 'PIPE %'`)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tenders WHERE title LIKE 'PIPE %'`) })

	// A dedicated source row keeps these tests from touching the health
	// counters of the real portals (last_sync_at is scheduling state).
	var sourceID string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO tender_sources (code, name, base_url, listing_url, jurisdiction, collection_method,
			poll_interval_minutes, rate_limit_rpm, is_enabled)
		VALUES ('pipeline_test', 'Pipeline test source', 'https://example.test',
		        'https://example.test/tenders', 'Islamabad', 'public_html', 60, 10, false)
		ON CONFLICT (code) DO UPDATE SET name = EXCLUDED.name
		RETURNING id::text`).Scan(&sourceID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tender_sources WHERE code = 'pipeline_test'`)
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(ingestion.NewStore(pool), log), pool, sourceID
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestSyncClassifiesExcludesAndQuarantines(t *testing.T) {
	runner, pool, sourceID := testRunner(t)

	src := &stubSource{rows: []sources.RawTender{
		{ // 1. a normal, publishable tender
			SourceCode: "stub", ExternalID: "p1", SourceURL: "https://example.test/p1",
			OrganizationRaw: "Capital Development Authority",
			Title:           "PIPE Supply of Stationery Items", PublishedRaw: "18 Dec, 2026", ClosingRaw: "30 Dec, 2026",
		},
		{ // 2. an auction — must never be published
			SourceCode: "stub", ExternalID: "p2", SourceURL: "https://example.test/p2",
			OrganizationRaw: "Capital Development Authority",
			Title:           "PIPE Open Auction of Surplus Vehicles", PublishedRaw: "18 Dec, 2026",
		},
		{ // 3. a job advert — must never be published
			SourceCode: "stub", ExternalID: "p3", SourceURL: "https://example.test/p3",
			OrganizationRaw: "Capital Development Authority",
			Title:           "PIPE Situation Vacant - Assistant Director BPS-17", PublishedRaw: "18 Dec, 2026",
		},
		{ // 4. an organisation we have not onboarded
			SourceCode: "stub", ExternalID: "p4", SourceURL: "https://example.test/p4",
			OrganizationRaw: "Atlantis Municipal Board",
			Title:           "PIPE Supply of Water Pumps",
		},
		{ // 5. same record as #1, re-published: must update, not duplicate
			SourceCode: "stub", ExternalID: "p1", SourceURL: "https://example.test/p1",
			OrganizationRaw: "Capital Development Authority",
			Title:           "PIPE Supply of Stationery Items", PublishedRaw: "18 Dec, 2026", ClosingRaw: "02 Jan, 2027",
		},
	}}

	stats, err := runner.Sync(context.Background(), src, sourceID, time.Time{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if stats.Fetched != 5 {
		t.Fatalf("fetched = %d", stats.Fetched)
	}
	if stats.Excluded != 2 {
		t.Fatalf("excluded = %d, want 2 (auction + job)", stats.Excluded)
	}
	if stats.Quarantined != 1 {
		t.Fatalf("quarantined = %d, want 1 (unknown org)", stats.Quarantined)
	}
	if stats.Created != 1 {
		t.Fatalf("created = %d, want 1", stats.Created)
	}
	if stats.Updated != 1 {
		t.Fatalf("updated = %d, want 1 (the re-published record)", stats.Updated)
	}
	if stats.Failed != 0 {
		t.Fatalf("failed = %d: %v", stats.Failed, stats.Err)
	}

	var published int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM tenders WHERE title LIKE 'PIPE %'`).Scan(&published); err != nil {
		t.Fatal(err)
	}
	if published != 1 {
		t.Fatalf("%d tenders stored, want exactly 1 (auctions/jobs/quarantined records must not be written)", published)
	}

	// The excluded and quarantined titles must not exist anywhere.
	for _, t2 := range []string{"PIPE Open Auction%", "PIPE Situation Vacant%", "PIPE Supply of Water Pumps%"} {
		var n int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM tenders WHERE title LIKE $1`, t2).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("%s was persisted", t2)
		}
	}
}

func TestSyncRecordsFailure(t *testing.T) {
	runner, pool, sourceID := testRunner(t)
	boom := errors.New("portal refused connection")
	src := &stubSource{err: boom}

	stats, err := runner.Sync(context.Background(), src, sourceID, time.Time{})
	if err == nil {
		t.Fatal("expected the fetch error to surface")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the wrapped fetch error", err)
	}
	if stats.Fetched != 0 {
		t.Fatalf("fetched = %d", stats.Fetched)
	}

	if err := RecordSyncLog(context.Background(), runner.Store, sourceID, stats); err != nil {
		t.Fatalf("record log: %v", err)
	}
	var status string
	var failures int
	if err := pool.QueryRow(context.Background(), `
		SELECT l.status, s.consecutive_failures
		FROM source_sync_logs l JOIN tender_sources s ON s.id = l.source_id
		WHERE l.source_id = $1 ORDER BY l.started_at DESC LIMIT 1`, sourceID).
		Scan(&status, &failures); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("log status = %q, want failed", status)
	}
	if failures < 1 {
		t.Fatalf("consecutive_failures = %d, want >= 1", failures)
	}

	// Reset so the seeded source stays clean for other tests.
	mustExec(t, pool, `UPDATE tender_sources SET consecutive_failures = 0, last_error = NULL WHERE id = '`+sourceID+`'`)
	mustExec(t, pool, `DELETE FROM source_sync_logs WHERE source_id = '`+sourceID+`'`)
}

func TestSyncSuccessLogResetsFailures(t *testing.T) {
	runner, pool, sourceID := testRunner(t)
	mustExec(t, pool, `UPDATE tender_sources SET consecutive_failures = 3, last_error = 'old error' WHERE id = '`+sourceID+`'`)

	src := &stubSource{rows: []sources.RawTender{{
		SourceCode: "stub", ExternalID: "p9", SourceURL: "https://example.test/p9",
		OrganizationRaw: "Capital Development Authority",
		Title:           "PIPE Recovered Sync", ClosingRaw: "30 Dec, 2026",
	}}}
	stats, err := runner.Sync(context.Background(), src, sourceID, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordSyncLog(context.Background(), runner.Store, sourceID, stats); err != nil {
		t.Fatal(err)
	}

	var failures int
	var lastErr *string
	var lastSuccess *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT consecutive_failures, last_error, last_success_at FROM tender_sources WHERE id = $1`, sourceID).
		Scan(&failures, &lastErr, &lastSuccess); err != nil {
		t.Fatal(err)
	}
	if failures != 0 || lastErr != nil || lastSuccess == nil {
		t.Fatalf("failures=%d lastErr=%v lastSuccess=%v", failures, lastErr, lastSuccess)
	}
}
