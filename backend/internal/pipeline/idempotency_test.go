package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tenderradar/backend/internal/sources"
)

// The spec §10 matrix asks for two guarantees that only mean something against
// a real database: a second identical crawl must write nothing at all, and a
// changed closing date must produce exactly one new version plus a change row
// naming the old and the new value. Both are checked here on the same row, so a
// bug that "fixes" one by weakening the other shows up immediately.

// pipeTender builds one record with a PIPE prefix so the shared cleanup in
// testRunner removes it, whatever the test that made it.
func pipeTender(extID, title, closing string) sources.RawTender {
	return sources.RawTender{
		SourceCode:      "stub",
		ExternalID:      extID,
		SourceURL:       "https://example.test/" + extID,
		OrganizationRaw: "Capital Development Authority",
		Title:           title,
		PublishedRaw:    "18 Dec, 2026",
		ClosingRaw:      closing,
	}
}

// counts returns the version, change and tender rows hanging off one external
// id, which is the smallest set of facts that proves a write did or did not
// happen.
func counts(t *testing.T, pool *pgxpool.Pool, extID string) (versions, changes int, currentVersion int) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT (SELECT count(*) FROM tender_versions v WHERE v.tender_id = t.id),
		       (SELECT count(*) FROM tender_changes c WHERE c.tender_id = t.id),
		       t.current_version
		FROM tenders t
		JOIN tender_source_records r ON r.tender_id = t.id
		WHERE r.external_id = $1 AND t.title LIKE 'PIPE %'`, extID).
		Scan(&versions, &changes, &currentVersion)
	if err != nil {
		t.Fatalf("counts(%s): %v", extID, err)
	}
	return versions, changes, currentVersion
}

// TestSecondSyncIsIdempotent is the spec's "running the same crawl twice creates
// no duplicates, no versions, no change records" requirement.
func TestSecondSyncIsIdempotent(t *testing.T) {
	runner, pool, sourceID := testRunner(t)
	ctx := context.Background()

	rows := []sources.RawTender{
		pipeTender("idem-1", "PIPE Supply of Stationery Items", "30 Dec, 2026"),
		pipeTender("idem-2", "PIPE Repair of Street Lights", "05 Jan, 2027"),
	}
	src := &stubSource{rows: rows}

	first, err := runner.Sync(ctx, src, sourceID, time.Time{})
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if first.Created != len(rows) {
		t.Fatalf("first sync created %d, want %d (stats: %+v)", first.Created, len(rows), first)
	}

	for _, r := range rows {
		v, c, cv := counts(t, pool, r.ExternalID)
		if v != 1 || cv != 1 {
			t.Fatalf("%s after first sync: versions=%d current=%d, want 1/1", r.ExternalID, v, cv)
		}
		if c != 0 {
			t.Fatalf("%s after first sync: %d change rows, want 0 (nothing changed yet)", r.ExternalID, c)
		}
	}

	second, err := runner.Sync(ctx, src, sourceID, time.Time{})
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if second.Created != 0 {
		t.Errorf("second sync created %d tenders, want 0", second.Created)
	}
	if second.Versioned != 0 {
		t.Errorf("second sync created %d versions, want 0", second.Versioned)
	}
	if second.Unchanged != len(rows) {
		t.Errorf("second sync counted %d unchanged, want %d (stats: %+v)",
			second.Unchanged, len(rows), second)
	}

	for _, r := range rows {
		v, c, cv := counts(t, pool, r.ExternalID)
		if v != 1 {
			t.Errorf("%s: %d versions after re-sync, want 1", r.ExternalID, v)
		}
		if c != 0 {
			t.Errorf("%s: %d change rows after re-sync, want 0", r.ExternalID, c)
		}
		if cv != 1 {
			t.Errorf("%s: current_version = %d after re-sync, want 1", r.ExternalID, cv)
		}
	}

	// A third run with a re-ordered page must also be a no-op: portals reshuffle
	// listings constantly, and order is not content.
	src.rows = []sources.RawTender{rows[1], rows[0]}
	third, err := runner.Sync(ctx, src, sourceID, time.Time{})
	if err != nil {
		t.Fatalf("third sync: %v", err)
	}
	if third.Created != 0 || third.Versioned != 0 || third.Unchanged != len(rows) {
		t.Errorf("re-ordered page was treated as a change: %+v", third)
	}
}

// TestClosingDateAmendmentCreatesVersion pins the exact scenario the spec names:
// 2027-01-15 → 2027-01-25.
func TestClosingDateAmendmentCreatesVersion(t *testing.T) {
	runner, pool, sourceID := testRunner(t)
	ctx := context.Background()

	const extID = "amend-1"
	src := &stubSource{rows: []sources.RawTender{
		pipeTender(extID, "PIPE Provision of Security Guards", "15 Jan, 2027"),
	}}
	if _, err := runner.Sync(ctx, src, sourceID, time.Time{}); err != nil {
		t.Fatalf("first sync: %v", err)
	}

	// The portal extends the deadline — the commonest amendment there is.
	src.rows = []sources.RawTender{
		pipeTender(extID, "PIPE Provision of Security Guards", "25 Jan, 2027"),
	}
	stats, err := runner.Sync(ctx, src, sourceID, time.Time{})
	if err != nil {
		t.Fatalf("amended sync: %v", err)
	}
	if stats.Versioned != 1 || stats.Updated != 1 || stats.Created != 0 {
		t.Fatalf("amended sync stats = %+v, want exactly 1 updated/versioned row", stats)
	}

	versions, changes, current := counts(t, pool, extID)
	if current != 2 {
		t.Errorf("current_version = %d, want 2", current)
	}
	if versions != 2 {
		t.Fatalf("%d rows in tender_versions, want 2 (both snapshots kept)", versions)
	}

	// Both versions must still be readable and must differ on the deadline.
	type snap struct {
		versionNo int
		closing   string
	}
	rows, err := pool.Query(context.Background(), `
		SELECT v.version_no, COALESCE(v.snapshot->>'closing_date', '')
		FROM tender_versions v JOIN tenders t ON t.id = v.tender_id
		JOIN tender_source_records r ON r.tender_id = t.id
		WHERE r.external_id = $1 ORDER BY v.version_no`, extID)
	if err != nil {
		t.Fatalf("read versions: %v", err)
	}
	var got []snap
	for rows.Next() {
		var s snap
		if err := rows.Scan(&s.versionNo, &s.closing); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	rows.Close()
	if len(got) != 2 || got[0].versionNo != 1 || got[1].versionNo != 2 {
		t.Fatalf("versions = %+v, want version_no 1 then 2", got)
	}
	if got[0].closing == got[1].closing {
		t.Errorf("both snapshots carry the same closing date (%q) — the old one was overwritten", got[0].closing)
	}
	if !containsDate(got[0].closing, "2027-01-15") {
		t.Errorf("version 1 closing = %q, want the original 2027-01-15", got[0].closing)
	}
	if !containsDate(got[1].closing, "2027-01-25") {
		t.Errorf("version 2 closing = %q, want the amended 2027-01-25", got[1].closing)
	}

	if changes == 0 {
		t.Fatal("no tender_changes row for an amended closing date")
	}
	var field, oldValue, newValue string
	err = pool.QueryRow(context.Background(), `
		SELECT c.field_name, COALESCE(c.old_value, ''), COALESCE(c.new_value, '')
		FROM tender_changes c JOIN tenders t ON t.id = c.tender_id
		JOIN tender_source_records r ON r.tender_id = t.id
		WHERE r.external_id = $1 ORDER BY c.detected_at DESC LIMIT 1`, extID).
		Scan(&field, &oldValue, &newValue)
	if err != nil {
		t.Fatalf("read change row: %v", err)
	}
	if field != "closing_date" {
		t.Errorf("change field = %q, want closing_date", field)
	}
	if !containsDate(oldValue, "2027-01-15") || !containsDate(newValue, "2027-01-25") {
		t.Errorf("change row old/new = %q/%q, want the 15 Jan and 25 Jan deadlines", oldValue, newValue)
	}
}

// TestUnchangedFieldsDoNotVersion is the guard against a versioning rule so
// eager that every crawl mints a version: only a real content change counts.
func TestUnchangedFieldsDoNotVersion(t *testing.T) {
	runner, pool, sourceID := testRunner(t)
	ctx := context.Background()

	const extID = "amend-2"
	row := pipeTender(extID, "PIPE Annual Maintenance of Lifts", "20 Feb, 2027")
	src := &stubSource{rows: []sources.RawTender{row}}
	if _, err := runner.Sync(ctx, src, sourceID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Same record, differently formatted date text the normaliser handles
	// identically: a re-worded page is not an amendment.
	src.rows = []sources.RawTender{pipeTender(extID, "PIPE Annual Maintenance of Lifts", "20 February 2027")}
	stats, err := runner.Sync(ctx, src, sourceID, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Versioned != 0 {
		t.Errorf("re-formatted deadline created a version (%+v); normalisation should absorb it", stats)
	}
	versions, changes, current := counts(t, pool, extID)
	if versions != 1 || current != 1 || changes != 0 {
		t.Errorf("versions=%d current=%d changes=%d, want 1/1/0", versions, current, changes)
	}
}

// containsDate reports whether a timestamp string falls on the given calendar
// date in Pakistan time, whatever layout the column used.
func containsDate(s, date string) bool {
	// The change log stores a bare day; the version snapshot stores a timestamp.
	if s == date {
		return true
	}
	formats := []string{time.RFC3339, time.RFC3339Nano, "2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05"}
	loc, err := time.LoadLocation("Asia/Karachi")
	if err != nil {
		loc = time.UTC
	}
	for _, f := range formats {
		if ts, err := time.Parse(f, s); err == nil {
			return ts.In(loc).Format("2006-01-02") == date
		}
	}
	return false
}
