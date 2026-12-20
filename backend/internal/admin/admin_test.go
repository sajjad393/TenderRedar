package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

type env struct {
	pool     *pgxpool.Pool
	repo     *Repo
	orgID    string
	orgName  string
	srcID    string
	adminUID string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping admin integration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	e := &env{pool: pool, repo: New(pool)}
	suffix := time.Now().UnixNano()
	slug := "admintest-" + itoa(suffix)

	e.orgName = "Admin Test Org " + itoa(suffix)
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug, organization_type, headquarters_city)
		VALUES ($1, $2, 'authority', 'Islamabad') RETURNING id::text`,
		e.orgName, slug).Scan(&e.orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO tender_sources
			(code, name, base_url, listing_url, jurisdiction, collection_method,
			 legal_review_status, allow_document_copy, is_enabled)
		VALUES ($1, $2, 'https://example.gov.pk', 'https://example.gov.pk/tenders',
		        'federal', 'public_html', 'pending', false, false)
		RETURNING id::text`,
		"adm"+itoa(suffix%1000000), "Admin Test Source "+itoa(suffix)).Scan(&e.srcID); err != nil {
		t.Fatalf("insert source: %v", err)
	}
	// The test brings its own admin rather than borrowing the first user in the
	// table: on a database freshly built from migrations there are no users at
	// all, and depending on one that happened to exist made this package pass
	// only against a development database that had been used before.
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name, role, email_verified_at)
		VALUES ($1, 'x', 'Admin Test Actor', 'admin', now())
		ON CONFLICT (email) DO UPDATE SET role = 'admin'
		RETURNING id::text`, "admin-test-"+itoa(suffix)+"@example.test").Scan(&e.adminUID); err != nil {
		t.Fatalf("create admin user: %v", err)
	}

	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM audit_logs WHERE entity_id IN
			(SELECT id::text FROM tenders WHERE organization_id = $1) OR entity_id = $1`, e.orgID)
		_, _ = pool.Exec(c, `UPDATE tenders SET merged_into_id = NULL WHERE organization_id = $1`, e.orgID)
		_, _ = pool.Exec(c, `DELETE FROM tender_documents WHERE source_id = $1`, e.srcID)
		_, _ = pool.Exec(c, `DELETE FROM tender_changes WHERE tender_id IN
			(SELECT id FROM tenders WHERE organization_id = $1)`, e.orgID)
		_, _ = pool.Exec(c, `DELETE FROM admin_reviews WHERE tender_id IN
			(SELECT id FROM tenders WHERE organization_id = $1)`, e.orgID)
		_, _ = pool.Exec(c, `DELETE FROM tenders WHERE organization_id = $1`, e.orgID)
		_, _ = pool.Exec(c, `DELETE FROM sync_requests WHERE source_id = $1`, e.srcID)
		_, _ = pool.Exec(c, `DELETE FROM tender_sources WHERE id = $1`, e.srcID)
		_, _ = pool.Exec(c, `DELETE FROM organization_aliases WHERE organization_id = $1`, e.orgID)
		_, _ = pool.Exec(c, `DELETE FROM organizations WHERE id = $1`, e.orgID)
		_, _ = pool.Exec(c, `DELETE FROM import_runs WHERE filename LIKE 'test-%'`)
		_, _ = pool.Exec(c, `DELETE FROM users WHERE email = $1`,
			"admin-test-"+itoa(suffix)+"@example.test")
	})
	return e
}

func (e *env) actor() AuditEntry {
	return AuditEntry{ActorID: e.adminUID, Action: "test", EntityType: "test", EntityID: "test"}
}

// tender creates a tender in this environment and returns its id and code.
func (e *env) tender(t *testing.T, title string, closing *time.Time, status string) (id, code string) {
	t.Helper()
	suffix := time.Now().UnixNano()
	var slug = fmt.Sprintf("adm-%d-%s", suffix, strings.ToLower(strings.ReplaceAll(title, " ", "-"))[:12])
	err := e.pool.QueryRow(context.Background(), `
		INSERT INTO tenders
			(slug, title, organization_id, organization_city, primary_source_id,
			 publication_date, closing_date, closing_precision, status, notice_type,
			 original_source_url, content_hash, is_published, in_v1_scope)
		VALUES ($1, $2, $3, 'Islamabad', $4, now() - interval '1 day', $5, 'unknown',
		        $6, 'tender', 'https://example.gov.pk/t', $7, true, true)
		RETURNING id::text, public_code`,
		slug, title, e.orgID, e.srcID, closing, status, "hash-"+itoa(suffix)).Scan(&id, &code)
	if err != nil {
		t.Fatalf("insert tender: %v", err)
	}
	return id, code
}

func (e *env) review(t *testing.T, reviewType, tenderID, candidateID string, payload map[string]any) string {
	t.Helper()
	body, _ := json.Marshal(payload)
	var id string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO admin_reviews (review_type, status, source_id, tender_id,
			candidate_tender_id, payload)
		VALUES ($1::review_type, 'open', $2, $3, $4, $5) RETURNING id::text`,
		reviewType, e.srcID, nullIfEmpty(tenderID), nullIfEmpty(candidateID), body).Scan(&id); err != nil {
		t.Fatalf("insert review: %v", err)
	}
	return id
}

func itoa(v int64) string { return fmt.Sprintf("%d", v) }

// ---------------------------------------------------------------------------
// Review resolution
// ---------------------------------------------------------------------------

// TestResolveMissingDeadlineSetsDate is the whole point of the review queue:
// the operator types the date from the scanned notice, and the record becomes
// complete and accurately labelled as manually verified.
func TestResolveMissingDeadlineSetsDate(t *testing.T) {
	e := newEnv(t)
	tenderID, _ := e.tender(t, "Supply of pipes", nil, "unknown")
	reviewID := e.review(t, "missing_closing_date", tenderID, "", map[string]any{
		"reason": "image-only scan",
	})

	rv, err := e.repo.ResolveReview(context.Background(), reviewID, Resolution{
		Action: "approve", Note: "read from the scanned notice, page 1", ClosingDate: "2027-03-15",
	}, e.actor())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if rv.Status != "approved" {
		t.Fatalf("status = %s", rv.Status)
	}

	var closing time.Time
	var precision, statusSource, status string
	if err := e.pool.QueryRow(context.Background(), `
		SELECT closing_date, closing_precision::text, status_source::text, status::text
		FROM tenders WHERE id = $1`, tenderID).Scan(&closing, &precision, &statusSource, &status); err != nil {
		t.Fatalf("read tender: %v", err)
	}
	pkt := time.FixedZone("PKT", 5*3600)
	if !closing.In(pkt).Equal(time.Date(2027, 3, 15, 0, 0, 0, 0, pkt)) {
		t.Fatalf("closing = %v", closing.In(pkt))
	}
	if precision != "exact" {
		t.Fatalf("precision = %s, want exact", precision)
	}
	if statusSource != "manual_override" {
		t.Fatalf("status_source = %s, want manual_override (it was set by a human)", statusSource)
	}
	if status == "unknown" {
		t.Fatal("status should have been derived from the new deadline")
	}

	// The change must be in the public change history, not only the audit log.
	var n int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM tender_changes WHERE tender_id = $1 AND field_name = 'closing_date'`,
		tenderID).Scan(&n); err != nil {
		t.Fatalf("changes: %v", err)
	}
	if n != 1 {
		t.Fatalf("tender_changes rows = %d", n)
	}
}

func TestResolveRequiresNoteAndValidDate(t *testing.T) {
	e := newEnv(t)
	tenderID, _ := e.tender(t, "Supply of valves", nil, "unknown")
	reviewID := e.review(t, "missing_closing_date", tenderID, "", nil)

	if _, err := e.repo.ResolveReview(context.Background(), reviewID,
		Resolution{Action: "approve", ClosingDate: "2027-01-01"}, e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a resolution without a note must be refused, got %v", err)
	}
	if _, err := e.repo.ResolveReview(context.Background(), reviewID,
		Resolution{Action: "approve", Note: "x", ClosingDate: "next tuesday"}, e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unparseable date must be refused, got %v", err)
	}
	if _, err := e.repo.ResolveReview(context.Background(), reviewID,
		Resolution{Action: "maybe", Note: "x"}, e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an unknown action must be refused, got %v", err)
	}

	// Still open after three failed attempts: nothing was half-applied.
	var status string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status::text FROM admin_reviews WHERE id = $1`, reviewID).Scan(&status); err != nil {
		t.Fatalf("read review: %v", err)
	}
	if status != "open" {
		t.Fatalf("status = %s, want open", status)
	}
}

// TestParseClosingAcceptsOperatorFormats covers the shapes an operator actually
// types or an HTML form actually posts.
func TestParseClosingAcceptsOperatorFormats(t *testing.T) {
	good := []string{
		"2027-01-20", "2027-01-20T11:00", "2027-01-20T11:00:00",
		"2027-01-20 11:00", "2027-01-20 11:00:00", "2027-01-20T11:00:00+05:00",
	}
	for _, in := range good {
		if _, err := parseClosing(in); err != nil {
			t.Fatalf("%q rejected: %v", in, err)
		}
	}
	for _, in := range []string{"", "20 Jan 2027", "tomorrow", "2027-13-40"} {
		if _, err := parseClosing(in); err == nil {
			t.Fatalf("%q should be rejected", in)
		}
	}
}

func TestResolveTwiceConflicts(t *testing.T) {
	e := newEnv(t)
	tenderID, _ := e.tender(t, "Supply of pumps", nil, "unknown")
	reviewID := e.review(t, "missing_closing_date", tenderID, "", nil)

	if _, err := e.repo.ResolveReview(context.Background(), reviewID,
		Resolution{Action: "reject", Note: "not a tender"}, e.actor()); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if _, err := e.repo.ResolveReview(context.Background(), reviewID,
		Resolution{Action: "approve", Note: "changed my mind", ClosingDate: "2027-01-01"},
		e.actor()); !errors.Is(err, ErrConflict) {
		t.Fatalf("second resolve = %v, want ErrConflict", err)
	}
}

func TestResolveUnknownOrganizationRelinks(t *testing.T) {
	e := newEnv(t)
	tenderID, _ := e.tender(t, "Construction of drain", nil, "unknown")
	otherOrg := ""
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO organizations (name, slug, organization_type, headquarters_city)
		VALUES ($1, $2, 'municipal', 'Rawalpindi') RETURNING id::text`,
		"Admin Relink Org "+itoa(time.Now().UnixNano()), "admintest-relink-"+itoa(time.Now().UnixNano())).Scan(&otherOrg); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `UPDATE tenders SET organization_id = $1 WHERE id = $2`, e.orgID, tenderID)
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM organizations WHERE id = $1`, otherOrg)
	})

	reviewID := e.review(t, "unknown_organization", tenderID, "", nil)
	if _, err := e.repo.ResolveReview(context.Background(), reviewID,
		Resolution{Action: "approve", Note: "it is the municipality"}, e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("approving without an organisation must fail, got %v", err)
	}

	if _, err := e.repo.ResolveReview(context.Background(), reviewID,
		Resolution{Action: "approve", Note: "it is the municipality", OrganizationID: otherOrg},
		e.actor()); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	var got string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT organization_id::text FROM tenders WHERE id = $1`, tenderID).Scan(&got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if got != otherOrg {
		t.Fatalf("organization = %s, want %s", got, otherOrg)
	}
}

// ---------------------------------------------------------------------------
// Merge
// ---------------------------------------------------------------------------

func TestMergeMovesEvidenceAndHidesLoser(t *testing.T) {
	e := newEnv(t)
	loserID, loserCode := e.tender(t, "Supply of cables", nil, "unknown")
	survivorID, survivorCode := e.tender(t, "Supply of cables (duplicate)", nil, "unknown")

	// A document and a change attached to the loser must survive the merge.
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO tender_documents (tender_id, source_id, doc_type, original_url, fetch_status, scan_status, ocr_status)
		VALUES ($1, $2, 'notice', 'https://example.gov.pk/loser.pdf', 'ok', 'clean', 'done')`,
		loserID, e.srcID); err != nil {
		t.Fatalf("insert doc: %v", err)
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO tender_changes (tender_id, version_no, field_name, new_value)
		VALUES ($1, 1, 'closing_date', '2027-01-01')`, loserID); err != nil {
		t.Fatalf("insert change: %v", err)
	}

	out, err := e.repo.Merge(context.Background(), loserCode, survivorCode, e.actor())
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if out.DocumentsMoved != 1 || out.ChangesMoved < 1 {
		t.Fatalf("outcome = %+v", out)
	}

	var mergedInto *string
	var published bool
	if err := e.pool.QueryRow(context.Background(),
		`SELECT merged_into_id::text, is_published FROM tenders WHERE id = $1`, loserID).Scan(&mergedInto, &published); err != nil {
		t.Fatalf("read loser: %v", err)
	}
	if mergedInto == nil || *mergedInto != survivorID {
		t.Fatalf("merged_into = %v", mergedInto)
	}
	if published {
		t.Fatal("the loser must be unpublished")
	}

	// The public read model must not show it any more.
	var visible int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM v_public_tenders WHERE id = $1`, loserID).Scan(&visible); err != nil {
		t.Logf("view check skipped: %v", err)
	} else if visible != 0 {
		t.Fatalf("merged tender still visible in v_public_tenders")
	}
}

func TestMergeRejectsSelfAndUnknown(t *testing.T) {
	e := newEnv(t)
	_, code := e.tender(t, "Supply of meters", nil, "unknown")
	if _, err := e.repo.Merge(context.Background(), code, code, e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self-merge = %v, want ErrInvalid", err)
	}
	if _, err := e.repo.Merge(context.Background(), code, "TR-999999", e.actor()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown target = %v, want ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// Sources
// ---------------------------------------------------------------------------

func TestPatchSourceAuditsAndEnforcesReviewer(t *testing.T) {
	e := newEnv(t)

	enabled := true
	src, err := e.repo.PatchSource(context.Background(), "adm"+itoa(0), SourcePatch{}, e.actor())
	_ = src
	if err == nil {
		t.Fatal("an empty patch must be refused")
	}
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}

	code := ""
	if err := e.pool.QueryRow(context.Background(),
		`SELECT code FROM tender_sources WHERE id = $1`, e.srcID).Scan(&code); err != nil {
		t.Fatalf("read code: %v", err)
	}

	got, err := e.repo.PatchSource(context.Background(), code,
		SourcePatch{IsEnabled: &enabled}, e.actor())
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if !got.IsEnabled {
		t.Fatal("is_enabled should now be true")
	}

	var n int
	if err := e.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit_logs
		WHERE action = 'source.update' AND entity_id = $1`, e.srcID).Scan(&n); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}

	// Approving records the reviewer and the timestamp (schema constraint 0003).
	approved := "approved"
	got, err = e.repo.PatchSource(context.Background(), code,
		SourcePatch{LegalReviewStatus: &approved, Note: "robots.txt allows /tenders"}, e.actor())
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if got.LegalReviewStatus != "approved" {
		t.Fatalf("legal status = %s", got.LegalReviewStatus)
	}
	var reviewedBy *string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT legal_reviewed_by::text FROM tender_sources WHERE id = $1`, e.srcID).Scan(&reviewedBy); err != nil {
		t.Fatalf("read: %v", err)
	}
	if reviewedBy == nil || *reviewedBy != e.adminUID {
		t.Fatalf("legal_reviewed_by = %v", reviewedBy)
	}

	// Re-sending the same values is a no-op, not an error (a UI may do it).
	if _, err := e.repo.PatchSource(context.Background(), code,
		SourcePatch{LegalReviewStatus: &approved}, e.actor()); err != nil {
		t.Fatalf("idempotent patch: %v", err)
	}
	if _, err := e.repo.PatchSource(context.Background(), code,
		SourcePatch{LegalReviewStatus: strptr("maybe")}, e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid legal status = %v", err)
	}
}

func TestRequestSyncDeduplicates(t *testing.T) {
	e := newEnv(t)
	code := ""
	if err := e.pool.QueryRow(context.Background(),
		`SELECT code FROM tender_sources WHERE id = $1`, e.srcID).Scan(&code); err != nil {
		t.Fatalf("read code: %v", err)
	}

	first, err := e.repo.RequestSync(context.Background(), code, "operator pressed sync", e.actor())
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	second, err := e.repo.RequestSync(context.Background(), code, "pressed again", e.actor())
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	if first != second {
		t.Fatalf("duplicate requests created two rows: %s vs %s", first, second)
	}

	n, err := e.repo.ConsumeSyncRequests(context.Background(), e.srcID)
	if err != nil || n != 1 {
		t.Fatalf("consume = %d, %v", n, err)
	}
	if n, _ := e.repo.ConsumeSyncRequests(context.Background(), e.srcID); n != 0 {
		t.Fatalf("second consume = %d, want 0", n)
	}

	// After consuming, a new request queues fresh work.
	third, err := e.repo.RequestSync(context.Background(), code, "after the pass", e.actor())
	if err != nil || third == first {
		t.Fatalf("third request = %s, %v", third, err)
	}
}

// ---------------------------------------------------------------------------
// Aliases
// ---------------------------------------------------------------------------

func TestAliasAddNormalisesAndRejectsCollisions(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	slug := ""
	if err := e.pool.QueryRow(ctx, `SELECT slug FROM organizations WHERE id = $1`, e.orgID).Scan(&slug); err != nil {
		t.Fatalf("read slug: %v", err)
	}

	org, err := e.repo.AddAlias(ctx, slug, "Capital Development Authority (CDA)", e.actor())
	if err != nil {
		t.Fatalf("add alias: %v", err)
	}
	if len(org.Aliases) != 1 {
		t.Fatalf("aliases = %v", org.Aliases)
	}

	// Federated case/punctuation differences must not create a second alias.
	if _, err := e.repo.AddAlias(ctx, slug, "capital development authority cda", e.actor()); err != nil {
		t.Fatalf("idempotent alias add: %v", err)
	}
	var normalized string
	if err := e.pool.QueryRow(ctx, `
		SELECT normalized_alias FROM organization_aliases WHERE organization_id = $1`,
		e.orgID).Scan(&normalized); err != nil {
		t.Fatalf("read alias: %v", err)
	}
	if strings.ContainsAny(normalized, " ()") {
		t.Fatalf("normalized alias %q still has punctuation", normalized)
	}

	// Removing it, then removing again, is a 404 the second time.
	if _, err := e.repo.RemoveAlias(ctx, slug, "Capital Development Authority (CDA)", e.actor()); err != nil {
		t.Fatalf("remove alias: %v", err)
	}
	if _, err := e.repo.RemoveAlias(ctx, slug, "Capital Development Authority (CDA)", e.actor()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove = %v, want ErrNotFound", err)
	}
}

// ---------------------------------------------------------------------------
// Import
// ---------------------------------------------------------------------------

func TestImportCSVReportsPerRow(t *testing.T) {
	e := newEnv(t)
	csv := "title,organization,source_url,closing,published\n" +
		"Supply of lab equipment," + e.orgName + ",https://example.gov.pk/one,2027-06-30,2026-12-01\n" +
		"," + e.orgName + ",https://example.gov.pk/two,,\n" + // missing title
		"Supply of furniture," + e.orgName + ",not-a-url,,\n" + // bad URL
		"Supply of uniforms,Nobody At All,https://example.gov.pk/three,,\n" // unknown org

	report, err := e.repo.Import(context.Background(), []byte(csv), "test-import.csv", "csv", e.actor())
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if report.Total != 4 || report.Created != 1 || report.Rejected != 3 {
		t.Fatalf("report = %+v", report)
	}
	if report.RunID == "" {
		t.Fatal("the run must be recorded")
	}
	for _, row := range report.Rows {
		if row.Row == 1 && row.Errors != nil {
			t.Fatalf("row 1 should have imported: %v", row.Errors)
		}
		if row.Row > 1 && len(row.Errors) == 0 {
			t.Fatalf("row %d should carry a reason", row.Row)
		}
	}

	// Re-importing the same good row updates rather than duplicating.
	report2, err := e.repo.Import(context.Background(), []byte(csv), "test-import.csv", "csv", e.actor())
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if report2.Created != 0 {
		t.Fatalf("second import created %d rows; it should have matched the existing record", report2.Created)
	}
}

func TestImportRejectsUnknownColumnsAndBadJSON(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// A typo'd header is the classic way to import 500 tenders with no deadlines.
	bad := "titel,organization,source_url\nx,y,z\n"
	if _, err := e.repo.Import(ctx, []byte(bad), "test-typo.csv", "csv", e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("typo header = %v, want ErrInvalid", err)
	}
	if _, err := e.repo.Import(ctx, []byte("{not json"), "test-bad.json", "json", e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad json = %v, want ErrInvalid", err)
	}
	if _, err := e.repo.Import(ctx, []byte(""), "test-empty.csv", "csv", e.actor()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty = %v, want ErrInvalid", err)
	}
}

func TestImportJSONAcceptsObjectAndArray(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	one := `{"title":"Supply of stationery","organization":"` + e.orgName + `",
	         "source_url":"https://example.gov.pk/json-one","closing":"2027-05-01"}`
	if _, err := e.repo.Import(ctx, []byte(one), "test-one.json", "json", e.actor()); err != nil {
		t.Fatalf("single object import: %v", err)
	}
	many := `[{"title":"Supply of chairs","organization":"` + e.orgName + `",
	           "source_url":"https://example.gov.pk/json-two"}]`
	report, err := e.repo.Import(ctx, []byte(many), "test-many.json", "json", e.actor())
	if err != nil {
		t.Fatalf("array import: %v", err)
	}
	if report.Total != 1 || report.Created != 1 {
		t.Fatalf("report = %+v", report)
	}
}

func strptr(v string) *string { return &v }
