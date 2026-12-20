package extract_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	. "github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/pipeline"
)

// flakyFetcher fails the way an upstream does — a timeout, a 5xx, or an empty
// listing. The test chooses which, so the retry *decision* is checked here
// without touching the network.
type flakyFetcher struct {
	err   error
	body  []byte
	calls int
}

func (f *flakyFetcher) Fetch(_ context.Context, _ string, rawURL, _ string, _ FetchOptions) (Page, error) {
	f.calls++
	if f.err != nil {
		return Page{}, f.err
	}
	return Page{
		URL: rawURL, ContentType: "text/html; charset=utf-8", Status: 200,
		FetchedAt: time.Now().UTC(), Body: f.body,
	}, nil
}

type retryFixture struct {
	store    *Store
	svc      *Service
	siteID   string
	targetID string
}

func (f *retryFixture) newJob(t *testing.T) string {
	t.Helper()
	job, err := f.store.CreateJob(context.Background(), f.siteID, f.targetID, "", "manual", 1)
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	return job.ID
}

func (f *retryFixture) load(t *testing.T, jobID string) (status string, attempt int, next *time.Time, finished *time.Time, msg string) {
	t.Helper()
	err := f.store.Pool().QueryRow(context.Background(), `
		SELECT status::text, attempt, next_attempt_at, finished_at, COALESCE(error_message,'')
		FROM web_jobs WHERE id = $1::uuid`, jobID).Scan(&status, &attempt, &next, &finished, &msg)
	if err != nil {
		t.Fatalf("load job %s: %v", jobID, err)
	}
	return status, attempt, next, finished, msg
}

// makeDue moves a pending retry into the past, which is what a clock advance
// does in production.
func (f *retryFixture) makeDue(t *testing.T, jobID string) {
	t.Helper()
	if _, err := f.store.Pool().Exec(context.Background(),
		`UPDATE web_jobs SET next_attempt_at = NOW() - interval '1 second' WHERE id = $1::uuid`, jobID); err != nil {
		t.Fatalf("make due: %v", err)
	}
}

func newRetryFixture(t *testing.T, fetcher Fetcher) *retryFixture {
	t.Helper()
	ctx := context.Background()
	pool := newTestPool(t)
	suffix := time.Now().UnixNano()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var ownerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name, role, email_verified_at)
		VALUES ($1, 'x', 'Retry Test Owner', 'user', now()) RETURNING id::text`,
		fmt.Sprintf("retry-owner-%d@example.test", suffix)).Scan(&ownerID); err != nil {
		t.Fatalf("insert owner: %v", err)
	}

	const domain = "retry-fixture.example"
	var siteID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO web_sites (owner_id, name, base_url, domain, category_hint, status, next_run_at)
		VALUES ($1, $2, $3, $4, 'tender', 'active', now()) RETURNING id::text`,
		ownerID, fmt.Sprint("retry-test-", suffix), "https://"+domain+"/", domain).Scan(&siteID); err != nil {
		t.Fatalf("insert site: %v", err)
	}

	cfg := Config{
		ItemSelector: "article.tender",
		Fields: []Field{
			{Name: "url", From: "attr", Selector: "a.detail", Attribute: "href", Absolute: true},
			{Name: "title", From: "text", Selector: "h3"},
		},
		CanonicalField: "url",
		TitleField:     "title",
		CategoryHint:   "tender",
	}
	cfg.Normalise()

	var targetID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO web_site_targets (site_id, label, url, method, config, config_version, is_active, approved_at)
		VALUES ($1, 'Listing', $2, 'html', $3::jsonb, 1, TRUE, now()) RETURNING id::text`,
		siteID, "https://"+domain+"/tenders", mustJSON(t, cfg)).Scan(&targetID); err != nil {
		t.Fatalf("insert target: %v", err)
	}

	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM web_record_changes WHERE record_id IN (SELECT id FROM web_records WHERE site_id = $1)`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM web_records WHERE site_id = $1`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM web_jobs WHERE site_id = $1`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM web_site_targets WHERE site_id = $1`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM web_sites WHERE id = $1`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM users WHERE id = $1`, ownerID)
	})

	store := NewStore(pool)
	router := pipeline.NewExtractTenderRouter(ingestion.NewStore(pool), pool, logger)
	engine := NewEngine(store, fetcher, router, logger)
	svc := NewService(store, engine, fetcher, nil, logger)
	return &retryFixture{store: store, svc: svc, siteID: siteID, targetID: targetID}
}

// TestFailedRunRetriesWithBackoffThenGivesUp is the whole lifecycle: a timeout
// is retried twice on a doubling schedule, and the third failure is final.
func TestFailedRunRetriesWithBackoffThenGivesUp(t *testing.T) {
	ctx := context.Background()
	fetcher := &flakyFetcher{err: errors.New("Get https://retry-fixture.example/tenders: net/http: request canceled (Client.Timeout exceeded)")}
	fx := newRetryFixture(t, fetcher)
	jobID := fx.newJob(t)

	if _, err := fx.svc.RunQueued(ctx, 10); err != nil {
		t.Fatalf("first run: %v", err)
	}
	status, attempt, next, finished, msg := fx.load(t, jobID)
	if status != "retrying" {
		t.Fatalf("after a timeout the job should be retrying, got %q (%s)", status, msg)
	}
	if attempt != 1 {
		t.Fatalf("attempt = %d, want 1", attempt)
	}
	if finished != nil {
		t.Fatal("a retrying job must not carry finished_at")
	}
	if next == nil {
		t.Fatal("a retrying job must carry next_attempt_at")
	}
	wait := time.Until(*next)
	if wait < 90*time.Second || wait > 130*time.Second {
		t.Fatalf("first backoff is %s, want about 2 minutes", wait)
	}
	if !contains(msg, "attempt 1 of 3") {
		t.Fatalf("the error message should say a retry is pending, got %q", msg)
	}

	// Not due yet: the worker must not pick it up early, and the scheduler must
	// not queue a second job for the same target while a retry is pending.
	if n, err := fx.svc.RunQueued(ctx, 10); err != nil || n != 0 {
		t.Fatalf("ran %d jobs before the backoff elapsed (err=%v), want 0", n, err)
	}
	var count int
	if err := fx.store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM web_jobs WHERE target_id = $1::uuid`, fx.targetID).Scan(&count); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if _, err := fx.svc.QueueScheduled(ctx, 10); err != nil {
		t.Fatalf("queue scheduled: %v", err)
	}
	var after int
	if err := fx.store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM web_jobs WHERE target_id = $1::uuid`, fx.targetID).Scan(&after); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	if after != count {
		t.Fatalf("the scheduler added a job for a target that is already retrying (%d → %d)", count, after)
	}

	// Second attempt: the backoff doubles.
	fx.makeDue(t, jobID)
	if _, err := fx.svc.RunQueued(ctx, 10); err != nil {
		t.Fatalf("second run: %v", err)
	}
	status, attempt, next, finished, _ = fx.load(t, jobID)
	if status != "retrying" || attempt != 2 || finished != nil {
		t.Fatalf("second attempt: status=%q attempt=%d finished=%v, want retrying/2/nil", status, attempt, finished)
	}
	if wait := time.Until(*next); wait < 3*time.Minute || wait > 5*time.Minute {
		t.Fatalf("second backoff is %s, want about 4 minutes", wait)
	}

	// Third attempt: the last one. Now the job is finished, and only now does the
	// site's failure streak move.
	fx.makeDue(t, jobID)
	if _, err := fx.svc.RunQueued(ctx, 10); err != nil {
		t.Fatalf("third run: %v", err)
	}
	status, attempt, next, finished, msg = fx.load(t, jobID)
	if status != "failed" {
		t.Fatalf("final status = %q, want failed", status)
	}
	if attempt != 3 {
		t.Fatalf("attempt = %d, want 3", attempt)
	}
	if next != nil {
		t.Fatalf("a finished job must clear next_attempt_at, got %v", next)
	}
	if finished == nil {
		t.Fatal("a finished job must record finished_at")
	}
	if contains(msg, "retrying at") {
		t.Fatalf("the last attempt must not promise another retry: %q", msg)
	}
	if fetcher.calls != 3 {
		t.Fatalf("fetcher called %d times, want 3", fetcher.calls)
	}
}

// TestZeroRecordRunIsNotRetried is the line request §12 draws: a page that
// fetches fine and yields nothing is a broken selector, not a flake. Retrying it
// would hammer the source every few minutes and hide the real problem.
func TestZeroRecordRunIsNotRetried(t *testing.T) {
	ctx := context.Background()
	fetcher := &flakyFetcher{body: []byte(`<html><body><p>nothing to see</p></body></html>`)}
	fx := newRetryFixture(t, fetcher)
	jobID := fx.newJob(t)

	if _, err := fx.svc.RunQueued(ctx, 10); err != nil {
		t.Fatalf("run: %v", err)
	}
	status, _, next, finished, msg := fx.load(t, jobID)
	if status != "failed" {
		t.Fatalf("zero records must be a failure, got %q", status)
	}
	if next != nil {
		t.Fatalf("a zero-record run must not be scheduled for retry, got %v", next)
	}
	if finished == nil {
		t.Fatal("a zero-record run is final and must record finished_at")
	}
	if fetcher.calls != 1 {
		t.Fatalf("fetcher called %d times, want 1 — no automatic retry", fetcher.calls)
	}
	if msg == "" {
		t.Fatal("the failure must carry a reason")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
