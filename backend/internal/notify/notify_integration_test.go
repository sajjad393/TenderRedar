package notify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests need the live schema: the matcher is a SQL function and the
// idempotency guarantee is a unique index, so a fake would prove nothing.

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Skipf("database unavailable: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("database unreachable: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newTestService(t *testing.T, pool *pgxpool.Pool) (*Service, *recorder) {
	t.Helper()
	rec := &recorder{}
	svc := NewService(pool, nil, rec, NewTokenSigner("test-secret-0123456789abcdefghij", time.Hour), "https://tenderradar.test")
	svc.Now = func() time.Time { return time.Now() }
	return svc, rec
}

// makeUser creates a throwaway subscriber and removes it (and everything that
// cascades from it) when the test ends.
func makeUser(t *testing.T, pool *pgxpool.Pool) (userID, email string) {
	t.Helper()
	email = fmt.Sprintf("alerts-test-%d@example.test", time.Now().UnixNano())
	err := pool.QueryRow(context.Background(), `
		INSERT INTO users (email, password_hash, full_name, role)
		VALUES ($1, 'x', 'Alerts Test', 'user')
		RETURNING id::text`, email).Scan(&userID)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM notification_deliveries WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM notification_preferences WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM saved_tenders WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM email_suppressions WHERE email = $1`, email)
		_, _ = pool.Exec(ctx, `DELETE FROM email_events WHERE email = $1`, email)
	})
	return userID, email
}

// seedTender inserts a published tender that belongs to *this* test, in a known
// city, and deletes it afterwards.
//
// The first version of these tests anchored on "the newest published tender in
// the database". That reads well and flakes in CI: `go test ./...` shares one
// database across packages, so another package's cleanup can delete the anchor
// between the SELECT and the assertion — which is exactly what happened on the
// run that printed "a city-wide alert for Rawalpindi matched nothing". A fixture
// a test owns cannot be deleted by a test it has never met.
func seedTender(t *testing.T, pool *pgxpool.Pool, city string) (tenderID, title string) {
	t.Helper()
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	title = fmt.Sprintf("Supply of water filtration plants %d", suffix)

	// manual_import only needs a review timestamp, not a named reviewer (the
	// constraint exempts it from legal_reviewed_by), which keeps this fixture out
	// of the operator's approval workflow.
	var sourceID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO tender_sources
			(code, name, base_url, listing_url, jurisdiction, collection_method,
			 legal_review_status, legal_reviewed_at, allow_document_copy, is_enabled)
		VALUES ($1, $2, 'https://www.cda.gov.pk', 'https://www.cda.gov.pk/tenders',
		        'federal', 'manual_import', 'approved', now(), true, true)
		RETURNING id::text`,
		fmt.Sprintf("notifytest%d", suffix%1000000), fmt.Sprintf("Notify Test Source %d", suffix)).Scan(&sourceID); err != nil {
		t.Fatalf("insert source: %v", err)
	}

	var orgID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug, organization_type, headquarters_city, v1_approved)
		VALUES ($1, $2, 'authority', $3::hq_city, TRUE) RETURNING id::text`,
		fmt.Sprintf("Notify Test Authority %d", suffix), fmt.Sprintf("notify-test-%d", suffix), city).Scan(&orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}

	if err := pool.QueryRow(ctx, `
		INSERT INTO tenders
			(slug, title, organization_id, organization_city, primary_source_id,
			 publication_date, closing_date, closing_precision, status, notice_type,
			 original_source_url, content_hash, is_published, in_v1_scope)
		VALUES ($1, $2, $3, $4::hq_city, $5,
		        now() - interval '1 day', now() + interval '20 days', 'exact', 'open', 'tender',
		        'https://www.cda.gov.pk/tenders', $6, true, true)
		RETURNING id::text`,
		fmt.Sprintf("notify-test-%d", suffix), title, orgID, city, sourceID,
		fmt.Sprintf("notifyhash-%d", suffix)).Scan(&tenderID); err != nil {
		t.Fatalf("insert tender: %v", err)
	}

	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM tender_versions WHERE tender_id = $1`, tenderID)
		_, _ = pool.Exec(c, `DELETE FROM tender_changes WHERE tender_id = $1`, tenderID)
		_, _ = pool.Exec(c, `DELETE FROM tenders WHERE id = $1`, tenderID)
		_, _ = pool.Exec(c, `DELETE FROM tender_sources WHERE id = $1`, sourceID)
		_, _ = pool.Exec(c, `DELETE FROM organizations WHERE id = $1`, orgID)
	})
	return tenderID, title
}

// TestMatcherFiltersCorreclty is the heart of §9.2: a preference must match on
// its own criteria and nothing else, and an empty preference must match nothing.
func TestMatcherFiltersCorrectly(t *testing.T) {
	pool := testPool(t)
	svc, _ := newTestService(t, pool)
	ctx := context.Background()
	userID, _ := makeUser(t, pool)

	// A tender this test owns, so a concurrent package cannot delete it mid-test.
	const wantCity = "Rawalpindi"
	wantID, wantTitle := seedTender(t, pool, wantCity)

	// Every tender the matcher returns must satisfy the criteria. Matching on
	// the city is the most reliable because it is a single enum.
	win := Window{Start: time.Now().AddDate(0, 0, -3650), End: time.Now()}
	got, err := svc.Matches(ctx, Preference{
		UserID: userID, Cities: []string{wantCity}, Cadence: Daily,
	}, win, 50)
	if err != nil {
		t.Fatalf("matches: %v", err)
	}
	if len(got) == 0 {
		t.Fatalf("a city-wide alert for %s matched nothing", wantCity)
	}
	found := false
	for _, m := range got {
		if m.HQCity != wantCity {
			t.Fatalf("matched %s in %s for a %s-only alert", m.PublicCode, m.HQCity, wantCity)
		}
		if m.ID == wantID {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %s in the results", wantID)
	}

	// A keyword taken from the title must find it too.
	word := firstWord(wantTitle)
	if len(word) >= 4 {
		byKeyword, err := svc.Matches(ctx, Preference{
			UserID: userID, Keywords: []string{word}, Cadence: Daily,
		}, win, 50)
		if err != nil {
			t.Fatalf("keyword matches: %v", err)
		}
		hit := false
		for _, m := range byKeyword {
			if m.ID == wantID {
				hit = true
				break
			}
		}
		if !hit {
			t.Errorf("keyword %q did not match %s (%q)", word, wantID, wantTitle)
		}
	}

	// An empty preference must match nothing. "Subscribed but picked nothing"
	// cannot mean "send me the entire country".
	empty, err := svc.Matches(ctx, Preference{UserID: userID, Cadence: Daily}, win, 50)
	if err != nil {
		t.Fatalf("empty matches: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("an empty preference matched %d tenders; it must match none", len(empty))
	}

	// A city nobody is in matches nothing.
	none, err := svc.Matches(ctx, Preference{
		UserID: userID, Cities: []string{"Other"}, Cadence: Daily,
	}, Window{Start: time.Now(), End: time.Now()}, 50)
	if err != nil {
		t.Fatalf("future window: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("a window that has not happened yet matched %d tenders", len(none))
	}

}

// TestQueueDueIsIdempotent is the promise that matters most: running the pass
// twice must not mail anyone twice.
func TestQueueDueIsIdempotent(t *testing.T) {
	pool := testPool(t)
	svc, rec := newTestService(t, pool)
	ctx := context.Background()
	userID, email := makeUser(t, pool)

	// Same reasoning as seedTender: the digest this test expects must come from a
	// tender the test owns, not from whichever row another package happens to
	// have left in the shared database.
	const city = "Islamabad"
	_, title := seedTender(t, pool, city)
	_ = title

	if _, err := svc.SavePreferences(ctx, userID, Preference{
		Cities: []string{city}, Cadence: Daily, IsEnabled: true,
	}); err != nil {
		t.Fatalf("save preferences: %v", err)
	}

	first, err := svc.QueueDue(ctx, 100)
	if err != nil {
		t.Fatalf("first queue pass: %v", err)
	}
	if first.Queued < 1 {
		t.Fatalf("first pass queued %d digests, expected at least ours", first.Queued)
	}

	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM notification_deliveries WHERE user_id = $1`, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("deliveries after first pass = %d, want 1", count)
	}

	// Second pass: same window, so the unique index must refuse a second row.
	second, err := svc.QueueDue(ctx, 100)
	if err != nil {
		t.Fatalf("second queue pass: %v", err)
	}
	if second.Queued > second.Considered {
		t.Fatalf("nonsense counts: %+v", second)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM notification_deliveries WHERE user_id = $1`, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("second pass created a duplicate: %d deliveries", count)
	}

	// Send, then run both phases again: a sent digest must still not repeat.
	sent, err := svc.SendQueued(ctx, 100)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if sent.Sent < 1 {
		t.Fatalf("nothing sent: %+v", sent)
	}
	if len(rec.messages()) == 0 {
		t.Fatal("sender was never called")
	}
	msg := rec.messages()[0]
	if msg.To != email {
		t.Fatalf("mailed %q, want %q", msg.To, email)
	}
	if msg.Headers["List-Unsubscribe"] == "" {
		t.Error("no unsubscribe header on the real digest")
	}

	if _, err := svc.QueueDue(ctx, 100); err != nil {
		t.Fatalf("third queue pass: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM notification_deliveries WHERE user_id = $1`, userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("a pass after delivery created %d deliveries", count)
	}

	var status string
	if err := pool.QueryRow(ctx, `
		SELECT status FROM notification_deliveries WHERE user_id = $1`, userID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "sent" {
		t.Fatalf("status = %q, want sent", status)
	}
}

// TestUnsubscribeByTokenAndSuppression covers §9.3 and §9.5 end to end.
func TestUnsubscribeByTokenAndSuppression(t *testing.T) {
	pool := testPool(t)
	svc, rec := newTestService(t, pool)
	ctx := context.Background()
	userID, email := makeUser(t, pool)

	var city string
	if err := pool.QueryRow(ctx, `
		SELECT organization_city::text FROM tenders
		WHERE is_published AND status <> 'closed' AND merged_into_id IS NULL LIMIT 1`).Scan(&city); err != nil {
		t.Skipf("no tenders: %v", err)
	}

	pref, err := svc.SavePreferences(ctx, userID, Preference{
		Cities: []string{city}, Cadence: Daily, IsEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	token, err := svc.Token.Sign(pref.ID)
	if err != nil {
		t.Fatal(err)
	}

	// A token for a preference that does not exist must not verify into a row.
	if _, err := svc.Unsubscribe(ctx, "total-nonsense"); err != ErrBadToken {
		t.Fatalf("garbage token: err = %v, want ErrBadToken", err)
	}

	unsub, err := svc.Unsubscribe(ctx, token)
	if err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	if unsub.IsEnabled {
		t.Fatal("preference still enabled after unsubscribing")
	}

	// Idempotent: clicking the link twice must not error.
	if _, err := svc.Unsubscribe(ctx, token); err != nil {
		t.Fatalf("second unsubscribe: %v", err)
	}

	// And the queue now skips them.
	before := len(rec.messages())
	if _, err := svc.QueueDue(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if len(rec.messages()) != before {
		t.Fatal("an unsubscribed user was mailed")
	}

	// A bounce webhook suppresses the address — including for a digest that was
	// already queued.
	if _, err := svc.SavePreferences(ctx, userID, Preference{
		Cities: []string{city}, Cadence: Daily, IsEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	action, err := svc.RecordEmailEvent(ctx, email, "bounce", "evt-1", map[string]any{"code": "550"})
	if err != nil {
		t.Fatalf("record bounce: %v", err)
	}
	if action != "suppressed" {
		t.Fatalf("action = %q, want suppressed", action)
	}

	suppressed, err := svc.IsSuppressed(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	if !suppressed {
		t.Fatal("a bounced address is not suppressed")
	}

	afterBounce := len(rec.messages())
	if _, err := svc.QueueDue(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SendQueued(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if len(rec.messages()) != afterBounce {
		t.Fatal("a suppressed address was mailed")
	}

	// The same webhook delivered twice must not suppress twice or error.
	again, err := svc.RecordEmailEvent(ctx, email, "bounce", "evt-1", nil)
	if err != nil {
		t.Fatalf("replayed webhook: %v", err)
	}
	if again != "duplicate" {
		t.Fatalf("replayed webhook action = %q, want duplicate", again)
	}

	// A later delivery proves the address works and lifts the bounce.
	if _, err := svc.RecordEmailEvent(ctx, email, "delivered", "evt-2", nil); err != nil {
		t.Fatal(err)
	}
	suppressed, err = svc.IsSuppressed(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	if suppressed {
		t.Fatal("a delivered event should clear a bounce suppression")
	}
}

// TestSavedTendersAndClosingSoon covers 7.8: bookmarks are per-user, resolve by
// public code, and drive the "closing soon" section of a digest.
func TestSavedTendersAndClosingSoon(t *testing.T) {
	pool := testPool(t)
	svc, _ := newTestService(t, pool)
	ctx := context.Background()
	userID, _ := makeUser(t, pool)

	var code, tenderID string
	if err := pool.QueryRow(ctx, `
		SELECT public_code, id::text FROM tenders
		WHERE is_published AND merged_into_id IS NULL LIMIT 1`).Scan(&code, &tenderID); err != nil {
		t.Skipf("no tenders: %v", err)
	}

	created, err := svc.SaveTender(ctx, userID, code, nil)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if !created {
		t.Fatal("first save should report created")
	}
	// Saving twice is a no-op, not an error: the button can be double-clicked.
	created, err = svc.SaveTender(ctx, userID, code, nil)
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if created {
		t.Fatal("second save reported a new row")
	}

	saved, err := svc.ListSaved(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0].TenderID != tenderID {
		t.Fatalf("saved = %+v", saved)
	}

	if _, err := svc.SaveTender(ctx, userID, "TR-999999", nil); err != ErrTenderNotFound {
		t.Fatalf("unknown code: err = %v, want ErrTenderNotFound", err)
	}

	// A bookmark with a deadline inside the horizon shows up; one outside does
	// not. Set the deadline directly so the test does not depend on seed data.
	_, err = pool.Exec(ctx, `UPDATE tenders SET closing_date = now() + interval '2 days',
		status = 'open' WHERE id = $1`, tenderID)
	if err != nil {
		t.Fatal(err)
	}
	soon, err := svc.SavedClosingSoon(ctx, userID, 7, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(soon) != 1 {
		t.Fatalf("closing-soon = %d, want 1", len(soon))
	}
	if !soon[0].Saved {
		t.Fatal("a saved tender must be marked as such in the digest")
	}

	if _, err := pool.Exec(ctx,
		`UPDATE tenders SET closing_date = now() + interval '30 days' WHERE id = $1`, tenderID); err != nil {
		t.Fatal(err)
	}
	soon, err = svc.SavedClosingSoon(ctx, userID, 7, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(soon) != 0 {
		t.Fatalf("a tender 30 days out appeared in the 7-day list")
	}

	removed, err := svc.UnsaveTender(ctx, userID, code)
	if err != nil {
		t.Fatal(err)
	}
	if !removed {
		t.Fatal("unsave reported nothing removed")
	}
	removed, err = svc.UnsaveTender(ctx, userID, code)
	if err != nil {
		t.Fatal(err)
	}
	if removed {
		t.Fatal("second unsave reported a removal")
	}
}

// TestPreferencesRoundTrip checks that ids are verified and names resolve.
func TestPreferencesRoundTrip(t *testing.T) {
	pool := testPool(t)
	svc, _ := newTestService(t, pool)
	ctx := context.Background()
	userID, _ := makeUser(t, pool)

	pref, err := svc.Preferences(ctx, userID)
	if err != nil {
		t.Fatalf("first visit: %v", err)
	}
	if pref.ID == "" {
		t.Fatal("no preference row was created")
	}
	if pref.HasCriteria {
		t.Fatal("a fresh preference should have no criteria")
	}

	var catID, catName string
	if err := pool.QueryRow(ctx, `SELECT id::text, name FROM categories LIMIT 1`).
		Scan(&catID, &catName); err == nil {
		saved, err := svc.SavePreferences(ctx, userID, Preference{
			Keywords: []string{"water"}, CategoryIDs: []string{catID},
			Cities: []string{"Islamabad"}, Cadence: Weekly, IsEnabled: true, QuietHours: true,
		})
		if err != nil {
			t.Fatalf("save: %v", err)
		}
		if saved.Cadence != "weekly" || !saved.HasCriteria {
			t.Fatalf("saved = %+v", saved)
		}
		if saved.CategoryNames[catID] != catName {
			t.Fatalf("category name did not resolve: %+v", saved.CategoryNames)
		}
		if len(saved.Keywords) != 1 || saved.Keywords[0] != "water" {
			t.Fatalf("keywords lost: %+v", saved.Keywords)
		}
	}

	// An id that does not exist must be rejected, not stored: a preference
	// pointing at a deleted category matches nothing forever, silently.
	if _, err := svc.SavePreferences(ctx, userID, Preference{
		CategoryIDs: []string{"00000000-0000-4000-8000-000000000000"}, Cadence: Daily, IsEnabled: true,
	}); err != ErrBadReference {
		t.Fatalf("unknown category: err = %v, want ErrBadReference", err)
	}
}

func TestSendTestRefusesEmptyCriteria(t *testing.T) {
	pool := testPool(t)
	svc, _ := newTestService(t, pool)
	ctx := context.Background()
	userID, _ := makeUser(t, pool)

	if _, err := svc.Preferences(ctx, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SendTest(ctx, userID); err != ErrNoCriteria {
		t.Fatalf("err = %v, want ErrNoCriteria", err)
	}
}

func TestReclaimStuckRequeues(t *testing.T) {
	pool := testPool(t)
	svc, rec := newTestService(t, pool)
	ctx := context.Background()
	userID, _ := makeUser(t, pool)

	var city string
	if err := pool.QueryRow(ctx, `
		SELECT organization_city::text FROM tenders
		WHERE is_published AND status <> 'closed' LIMIT 1`).Scan(&city); err != nil {
		t.Skipf("no tenders: %v", err)
	}
	if _, err := svc.SavePreferences(ctx, userID, Preference{
		Cities: []string{city}, Cadence: Daily, IsEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.QueueDue(ctx, 100); err != nil {
		t.Fatal(err)
	}

	// Simulate a sender that died mid-conversation.
	if _, err := pool.Exec(ctx, `
		UPDATE notification_deliveries
		SET status = 'sending', claimed_at = now() - interval '30 minutes', claimed_by = 'dead-worker'
		WHERE user_id = $1`, userID); err != nil {
		t.Fatal(err)
	}

	n, err := svc.ReclaimStuck(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("reclaimed %d stuck deliveries, want at least 1", n)
	}

	var status string
	var attempts int
	if err := pool.QueryRow(ctx, `
		SELECT status, attempts FROM notification_deliveries WHERE user_id = $1`,
		userID).Scan(&status, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != "queued" {
		t.Fatalf("status = %q, want queued", status)
	}
	if attempts != 0 {
		t.Fatalf("a reclaimed delivery should not count an attempt it never made: %d", attempts)
	}

	// And the next send pass actually sends it.
	res, err := svc.SendQueued(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent < 1 {
		t.Fatalf("reclaimed digest was not sent: %+v", res)
	}
	if len(rec.messages()) == 0 {
		t.Fatal("sender never called")
	}
}

func firstWord(s string) string {
	for _, f := range splitNonLetter(s) {
		if len(f) >= 4 {
			return f
		}
	}
	return ""
}

func splitNonLetter(s string) []string {
	var out []string
	cur := make([]rune, 0, 16)
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			cur = append(cur, r)
			continue
		}
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	if len(cur) > 0 {
		out = append(out, string(cur))
	}
	return out
}

var _ = filepath.Join
