package documents

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/sources"
	"github.com/tenderradar/backend/internal/storage"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

type fakeGetter map[string]*sources.Response

func (f fakeGetter) Get(_ context.Context, u string) (*sources.Response, error) {
	if r, ok := f[u]; ok {
		return r, nil
	}
	return nil, errors.New("documents: stub has no response for " + u)
}

type fakeScanner struct {
	verdict ScanResult
	err     error
	calls   int
}

func (f *fakeScanner) Scan(context.Context, []byte) (ScanResult, error) {
	f.calls++
	return f.verdict, f.err
}

type fakeOCR struct {
	res   TextResult
	err   error
	calls int
}

func (f *fakeOCR) Extract(context.Context, []byte) (TextResult, error) {
	f.calls++
	return f.res, f.err
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

type fixture struct {
	pool     *pgxpool.Pool
	svc      *Service
	tenderID string
	sourceID string
	code     string
	scanner  *fakeScanner
	ocr      *fakeOCR
	getter   fakeGetter
}

func newFixture(t *testing.T, allowCopy bool) *fixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping document pipeline integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	slug := "docs-test-" + itoa(suffix)

	// The fixture brings its own legal reviewer. Relying on "whichever user
	// exists" made this package pass only when another package had already
	// created a user in the shared test database: on a clean database (CI, or
	// this package run alone) tender_sources.legal_reviewed_by was NULL and the
	// sources_legal_requires_review constraint rejected the insert.
	var reviewerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name, role, email_verified_at)
		VALUES ($1, 'x', 'Docs Test Reviewer', 'reviewer', now()) RETURNING id::text`,
		"docs-reviewer-"+itoa(suffix)+"@example.test").Scan(&reviewerID); err != nil {
		t.Fatalf("insert reviewer: %v", err)
	}

	// Ardent test rows: org -> source -> tender, all namespaced so reruns do not
	// collide with the seeded CDA/NUST data.
	var orgID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug, organization_type, headquarters_city)
		VALUES ($1, $2, 'federal', 'Islamabad') RETURNING id::text`,
		"Docs Test Org "+itoa(suffix), slug).Scan(&orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	var sourceID string
	// legal_review_status = 'approved' and allow_document_copy are the two flags
	// the pipeline must honour; the test swings allow_document_copy per case.
	if err := pool.QueryRow(ctx, `
		INSERT INTO tender_sources
			(code, name, base_url, listing_url, jurisdiction, collection_method,
			 legal_review_status, legal_reviewed_at, legal_reviewed_by,
			 allow_document_copy, is_enabled)
		VALUES ($1, $2, 'https://www.cda.gov.pk', 'https://www.cda.gov.pk/tenders',
		        'federal', 'public_html', 'approved', now(), $4, $3, true)
		RETURNING id::text`,
		"doctest"+itoa(suffix%1000000), "Docs Test Source "+itoa(suffix), allowCopy,
		reviewerID).Scan(&sourceID); err != nil {
		t.Fatalf("insert source: %v", err)
	}
	var tenderID, code string
	if err := pool.QueryRow(ctx, `
		INSERT INTO tenders
			(slug, title, organization_id, organization_city, primary_source_id,
			 publication_date, closing_date, closing_precision, status, notice_type,
			 original_source_url, content_hash, is_published, in_v1_scope)
		VALUES ($1, 'Supply of water filtration plants', $2, 'Islamabad', $3,
		        now() - interval '2 days', NULL, 'unknown', 'unknown', 'tender',
		        'https://www.cda.gov.pk/tenders', $4, true, true)
		RETURNING id::text, public_code`,
		slug+"-t1", orgID, sourceID, "testhash-"+itoa(suffix)).Scan(&tenderID, &code); err != nil {
		t.Fatalf("insert tender: %v", err)
	}

	// Cleanup in reverse dependency order.
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM admin_reviews WHERE tender_id = $1`, tenderID)
		_, _ = pool.Exec(c, `DELETE FROM tender_changes WHERE tender_id = $1`, tenderID)
		_, _ = pool.Exec(c, `DELETE FROM tender_documents WHERE tender_id = $1`, tenderID)
		_, _ = pool.Exec(c, `DELETE FROM tenders WHERE id = $1`, tenderID)
		_, _ = pool.Exec(c, `DELETE FROM tender_sources WHERE id = $1`, sourceID)
		_, _ = pool.Exec(c, `DELETE FROM organizations WHERE id = $1`, orgID)
		_, _ = pool.Exec(c, `DELETE FROM users WHERE id = $1`, reviewerID)
	})

	store, err := storage.NewLocal(filepath.Join(t.TempDir(), "storage"),
		[]byte("0123456789abcdef0123456789abcdef"), 8<<20)
	if err != nil {
		t.Fatalf("storage: %v", err)
	}

	f := &fixture{pool: pool, tenderID: tenderID, sourceID: sourceID, code: code,
		scanner: &fakeScanner{verdict: ScanResult{Clean: true}},
		ocr:     &fakeOCR{res: TextResult{Text: "no date here", Pages: 1, Engine: "tesseract"}},
		getter:  fakeGetter{}}
	f.svc = NewService(pool, &Fetcher{Client: f.getter}, f.scanner, f.ocr, store,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return f
}

func (f *fixture) addDoc(url, body string, ct string) {
	f.getter[url] = &sources.Response{URL: url, Status: 200, ContentType: ct, Body: []byte(body)}
}

func (f *fixture) doc(extra ...string) sources.RawDocument {
	d := sources.RawDocument{DocType: "notice", Title: "Notice", URL: "https://www.cda.gov.pk/n1.pdf"}
	return d
}

func (f *fixture) run(t *testing.T, docs ...sources.RawDocument) Stats {
	t.Helper()
	stats, err := f.svc.IngestDocuments(context.Background(), f.tenderID, f.sourceID, f.code, docs)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	return stats
}

func (f *fixture) docRow(t *testing.T, url string) (storageKey *string, scan, ocr string, chars int, status string) {
	t.Helper()
	err := f.pool.QueryRow(context.Background(), `
		SELECT storage_key, scan_status, ocr_status, COALESCE(extracted_chars,0), fetch_status
		FROM tender_documents WHERE tender_id = $1 AND original_url = $2`,
		f.tenderID, url).Scan(&storageKey, &scan, &ocr, &chars, &status)
	if err != nil {
		t.Fatalf("read doc row: %v", err)
	}
	return
}

func (f *fixture) closing(t *testing.T) (*time.Time, string, string) {
	t.Helper()
	var at *time.Time
	var precision, status string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT closing_date, closing_precision, status FROM tenders WHERE id = $1`,
		f.tenderID).Scan(&at, &precision, &status); err != nil {
		t.Fatalf("read tender: %v", err)
	}
	return at, precision, status
}

func (f *fixture) openReviews(t *testing.T) map[string]int {
	t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT review_type::text, count(*) FROM admin_reviews
		 WHERE tender_id = $1 AND status = 'open' GROUP BY 1`, f.tenderID)
	if err != nil {
		t.Fatalf("reviews: %v", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatalf("scan review: %v", err)
		}
		out[k] = n
	}
	return out
}

// ---------------------------------------------------------------------------
// Behaviour
// ---------------------------------------------------------------------------

// TestDocumentPipelineFillsDeadlineFromText is the golden path: a clean PDF with
// a text layer whose deadline the tender row did not have.
func TestDocumentPipelineFillsDeadlineFromText(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/n1.pdf"
	f.addDoc(url, "%PDF-1.4 notice", "application/pdf")
	f.ocr.res = TextResult{
		Text:   "CAPITAL DEVELOPMENT AUTHORITY\nClosing Date & Time: 18/12/2099 11:00 AM",
		Pages:  1,
		Engine: "tesseract",
	}

	stats := f.run(t, f.doc())
	if stats.Fetched != 1 || stats.Clean != 1 || stats.OCRDone != 1 || stats.Deadlines != 1 {
		t.Fatalf("unexpected stats %+v", stats)
	}

	key, scan, ocr, chars, fetch := f.docRow(t, url)
	if key == nil || *key == "" {
		t.Fatal("document copy should be stored when allow_document_copy is true")
	}
	if scan != "clean" || ocr != "done" || fetch != "ok" {
		t.Fatalf("scan=%s ocr=%s fetch=%s", scan, ocr, fetch)
	}
	if chars == 0 {
		t.Fatal("extracted_chars should be recorded for the admin UI")
	}

	at, precision, status := f.closing(t)
	if at == nil {
		t.Fatal("closing date should have been filled from the document")
	}
	if want := time.Date(2099, 12, 18, 11, 0, 0, 0, time.FixedZone("PKT", 5*3600)); !at.Equal(want) {
		t.Fatalf("closing = %s, want %s", at, want)
	}
	if precision != "exact" {
		t.Fatalf("precision = %s, want exact (the text carried a time)", precision)
	}
	if status == "unknown" {
		t.Fatal("status should have been derived from the recovered deadline")
	}

	var changed int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM tender_changes
		WHERE tender_id = $1 AND field_name = 'closing_date'`, f.tenderID).Scan(&changed); err != nil {
		t.Fatalf("changes: %v", err)
	}
	if changed != 1 {
		t.Fatalf("tender_changes rows = %d, want 1 (the change must be auditable)", changed)
	}
}

// TestDocumentPipelineRespectsCopyGate: restricted sources are linked, not hosted.
func TestDocumentPipelineRespectsCopyGate(t *testing.T) {
	f := newFixture(t, false)
	const url = "https://www.cda.gov.pk/n1.pdf"
	f.addDoc(url, "%PDF-1.4 notice", "application/pdf")

	stats := f.run(t, f.doc())
	if stats.Stored != 0 {
		t.Fatalf("no local copy may be written for a link-only source: %+v", stats)
	}
	key, scan, _, _, _ := f.docRow(t, url)
	if key != nil {
		t.Fatalf("storage_key = %v, want NULL", *key)
	}
	if scan != "clean" {
		t.Fatalf("scan status = %s", scan)
	}
}

// TestDocumentPipelineRejectsInfectedFile: an infected file is recorded, never
// copied, never read, and never used as evidence.
func TestDocumentPipelineRejectsInfectedFile(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/n1.pdf"
	f.addDoc(url, "%PDF-1.4 eicar", "application/pdf")
	f.scanner.verdict = ScanResult{Clean: false, Signature: "Eicar-Test-Signature"}
	f.ocr.res = TextResult{Text: "Closing Date: 18/12/2099 11:00 AM"}

	stats := f.run(t, f.doc())
	if stats.Infected != 1 || stats.Clean != 0 {
		t.Fatalf("stats %+v", stats)
	}
	if f.ocr.calls != 0 {
		t.Fatal("infected files must never be handed to the text extractor")
	}
	key, scan, ocr, _, _ := f.docRow(t, url)
	if scan != "infected" {
		t.Fatalf("scan = %s, want infected", scan)
	}
	if ocr != OcrNotNeeded {
		t.Fatalf("ocr = %s, want %s", ocr, OcrNotNeeded)
	}
	if key != nil {
		t.Fatal("infected bytes must be removed from the served store")
	}
	if at, _, _ := f.closing(t); at != nil {
		t.Fatal("an infected document must not set a deadline")
	}
}

// TestDocumentPipelineScannerOutageFailsSafe: no verdict means no copy and no
// serving — but the row and the reason survive.
func TestDocumentPipelineScannerOutageFailsSafe(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/n1.pdf"
	f.addDoc(url, "%PDF-1.4 notice", "application/pdf")
	f.scanner.err = ErrScannerUnavailable

	stats := f.run(t, f.doc())
	if stats.Unscanned != 1 {
		t.Fatalf("stats %+v", stats)
	}
	key, scan, ocr, _, _ := f.docRow(t, url)
	if scan != "pending" {
		t.Fatalf("scan = %s, want pending (unverified)", scan)
	}
	if ocr != OcrNotNeeded {
		t.Fatal("unscanned bytes must not be parsed")
	}
	if key != nil {
		t.Fatalf("storage_key = %v; unscanned bytes must not be kept", *key)
	}
}

// TestDocumentPipelineImageOnlyScanQueuesReview is the CDA situation: a clean
// PDF with no text layer. The deadline stays NULL and a human is asked.
func TestDocumentPipelineImageOnlyScanQueuesReview(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/n1.pdf"
	f.addDoc(url, "%PDF-1.4 scan", "application/pdf")
	f.ocr.err = ErrOCRUnavailable
	f.ocr.res = TextResult{NeedsRaster: true, Engine: "none", Reason: "no pdftoppm"}

	stats := f.run(t, f.doc())
	if stats.OCRBlocked != 1 {
		t.Fatalf("stats %+v", stats)
	}
	_, _, ocrStatus, _, _ := f.docRow(t, url)
	if ocrStatus != "unavailable" {
		t.Fatalf("ocr = %s, want unavailable", ocrStatus)
	}
	if at, precision, status := f.closing(t); at != nil || precision != "unknown" || status != "unknown" {
		t.Fatalf("nothing may be invented: closing=%v precision=%s status=%s", at, precision, status)
	}
	if n := f.openReviews(t)["missing_closing_date"]; n != 1 {
		t.Fatalf("missing_closing_date reviews = %d, want 1", n)
	}

	// Re-running the same document must not spam the queue.
	f.run(t, f.doc())
	if n := f.openReviews(t)["missing_closing_date"]; n != 1 {
		t.Fatalf("re-ingest duplicated the review: %d open", n)
	}
}

// TestDocumentPipelineDeadlineConflictIsReviewed: a structured date and OCR that
// disagree by days is an amendment, not an overwrite.
func TestDocumentPipelineDeadlineConflictIsReviewed(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/n1.pdf"
	f.addDoc(url, "%PDF-1.4 notice", "application/pdf")
	f.ocr.res = TextResult{Text: "Last date for submission of bids: 02/01/2099 at 1130 hours"}

	if _, err := f.pool.Exec(context.Background(), `
		UPDATE tenders SET closing_date = '2099-03-01 10:00:00+05',
		       closing_precision = 'exact', status = 'open' WHERE id = $1`, f.tenderID); err != nil {
		t.Fatalf("seed structured date: %v", err)
	}

	stats := f.run(t, f.doc())
	if stats.Deadlines != 0 {
		t.Fatal("a conflicting extraction must not be applied")
	}
	if n := f.openReviews(t)["conflicting_amendment"]; n != 1 {
		t.Fatalf("conflicting_amendment reviews = %d, want 1", n)
	}
	at, _, _ := f.closing(t)
	if at == nil || !at.In(time.FixedZone("PKT", 5*3600)).Equal(
		time.Date(2099, 3, 1, 10, 0, 0, 0, time.FixedZone("PKT", 5*3600))) {
		t.Fatalf("the structured date must be preserved, got %v", at)
	}
}

// TestDocumentPipelineRecordsFetchFailure keeps the listing usable when a PDF
// link rots.
func TestDocumentPipelineRecordsFetchFailure(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/gone.pdf" // no stub -> client error

	stats := f.run(t, sources.RawDocument{DocType: "notice", URL: url})
	if stats.Failed != 1 {
		t.Fatalf("stats %+v", stats)
	}
	var fetch, scan string
	var errText *string
	if err := f.pool.QueryRow(context.Background(), `
		SELECT fetch_status, scan_status, fetch_error FROM tender_documents
		WHERE tender_id = $1 AND original_url = $2`, f.tenderID, url).Scan(&fetch, &scan, &errText); err != nil {
		t.Fatalf("read: %v", err)
	}
	if fetch != "failed" || errText == nil || *errText == "" {
		t.Fatalf("fetch=%s err=%v", fetch, errText)
	}
	if f.scanner.calls != 0 {
		t.Fatal("nothing was fetched, so nothing should have been scanned")
	}
}

// TestDocumentPipelineIsIdempotent: ingesting the same URL twice updates the
// existing row rather than creating a second document.
func TestDocumentPipelineIsIdempotent(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/n1.pdf"
	f.addDoc(url, "%PDF-1.4 notice", "application/pdf")

	f.run(t, f.doc())
	f.run(t, f.doc())

	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM tender_documents WHERE tender_id = $1`, f.tenderID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("document rows = %d, want 1", n)
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// Queue behaviour
// ---------------------------------------------------------------------------

func TestQueueIsIdempotent(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/q1.pdf"
	f.addDoc(url, "%PDF-1.4 notice", "application/pdf")
	docs := []sources.RawDocument{{DocType: "advertisement", URL: url}}

	n1, err := f.svc.Queue(context.Background(), f.tenderID, f.sourceID, docs)
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	n2, err := f.svc.Queue(context.Background(), f.tenderID, f.sourceID, docs)
	if err != nil {
		t.Fatalf("re-queue: %v", err)
	}
	if n1 != 1 || n2 != 0 {
		t.Fatalf("queued = %d then %d, want 1 then 0", n1, n2)
	}

	// The queue is visible before any work happens: that is what lets the
	// scheduler stay fast and the document pass stay separate.
	pending, _, err := f.svc.QueueDepth(context.Background())
	if err != nil {
		t.Fatalf("depth: %v", err)
	}
	if pending < 1 {
		t.Fatalf("queue depth = %d, want at least the queued row", pending)
	}
}

func TestProcessPendingDrainsQueue(t *testing.T) {
	f := newFixture(t, true)
	urls := []string{"https://www.cda.gov.pk/d1.pdf", "https://www.cda.gov.pk/d2.pdf"}
	for _, u := range urls {
		f.addDoc(u, "%PDF-1.4 notice", "application/pdf")
	}
	if _, err := f.svc.Queue(context.Background(), f.tenderID, f.sourceID, []sources.RawDocument{
		{DocType: "notice", URL: urls[0]},
		{DocType: "notice", URL: urls[1]},
	}); err != nil {
		t.Fatalf("queue: %v", err)
	}

	stats, err := f.svc.ProcessPending(context.Background(), 50)
	if err != nil {
		t.Fatalf("process: %v", err)
	}
	if stats.Seen < 2 {
		t.Fatalf("processed %d documents, want at least 2", stats.Seen)
	}
	for _, u := range urls {
		key, scan, _, _, fetch := f.docRow(t, u)
		if fetch != "ok" || scan != ScanClean || key == nil {
			t.Fatalf("%s: fetch=%s scan=%s key=%v", u, fetch, scan, key)
		}
	}
	// Nothing of ours is left outstanding.
	var pending int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM tender_documents
		WHERE tender_id = $1 AND (fetch_status IN ('pending','failed') OR ocr_status = 'pending')`,
		f.tenderID).Scan(&pending); err != nil {
		t.Fatalf("count: %v", err)
	}
	if pending != 0 {
		t.Fatalf("%d rows still queued", pending)
	}
}

func TestMaxAttemptsStopsRetryingDeadLinks(t *testing.T) {
	f := newFixture(t, true)
	const url = "https://www.cda.gov.pk/dead.pdf" // no stub: always fails

	if _, err := f.svc.Queue(context.Background(), f.tenderID, f.sourceID,
		[]sources.RawDocument{{DocType: "notice", URL: url}}); err != nil {
		t.Fatalf("queue: %v", err)
	}
	for i := 0; i < MaxAttempts+2; i++ {
		if _, err := f.svc.ProcessPending(context.Background(), 50); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}

	var attempts int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT fetch_attempts FROM tender_documents WHERE tender_id = $1 AND original_url = $2`,
		f.tenderID, url).Scan(&attempts); err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	if attempts != MaxAttempts {
		t.Fatalf("attempts = %d, want exactly %d (retries must stop)", attempts, MaxAttempts)
	}
}
