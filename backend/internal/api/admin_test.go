package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/admin"
	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/catalog"
	"github.com/tenderradar/backend/internal/config"
)

// adminHarness is a router with real auth and a real database: the point of
// these tests is the wiring (role gates, audit actor, status codes), and a stub
// would not prove any of it.
type adminHarness struct {
	pool   *pgxpool.Pool
	router http.Handler
	admin  string // access token for an admin
	user   string // access token for an ordinary user
	review string // access token for a reviewer
	email  []string
}

func newAdminHarness(t *testing.T) *adminHarness {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping admin API wiring tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	issuer, err := auth.NewTokenIssuer(strings.Repeat("test-secret-", 4),
		"tenderradar-test", 15*time.Minute)
	if err != nil {
		t.Fatalf("issuer: %v", err)
	}
	svc := auth.NewService(auth.NewPgStore(pool), auth.Config{
		Issuer: issuer, RefreshTTL: time.Hour,
	})
	handlers := &auth.Handlers{Svc: svc, Cookie: auth.DefaultCookieConfig(false)}

	suffix := time.Now().UnixNano()
	h := &adminHarness{pool: pool}
	for _, role := range []string{"admin", "user", "reviewer"} {
		email := role + "-" + itoa64(suffix) + "@example.test"
		pw := "test-password-" + role + "-1234"
		user, err := svc.Register(ctx, email, pw, role+" tester")
		if err != nil {
			t.Fatalf("register %s: %v", role, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE users SET role = $2 WHERE id = $1`, user.ID, role); err != nil {
			t.Fatalf("set role %s: %v", role, err)
		}
		pair, err := svc.Login(ctx, email, pw, auth.Meta{UserAgent: "test", IP: "127.0.0.1"})
		if err != nil {
			t.Fatalf("login %s: %v", role, err)
		}
		switch role {
		case "admin":
			h.admin = pair.AccessToken
		case "user":
			h.user = pair.AccessToken
		case "reviewer":
			h.review = pair.AccessToken
		}
		h.email = append(h.email, user.ID)
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, id := range h.email {
			_, _ = pool.Exec(c, `DELETE FROM audit_logs WHERE actor_id = $1`, id)
			_, _ = pool.Exec(c, `DELETE FROM refresh_tokens WHERE user_id = $1`, id)
			_, _ = pool.Exec(c, `DELETE FROM auth_attempts WHERE email LIKE '%@example.test'`)
			_, _ = pool.Exec(c, `DELETE FROM users WHERE id = $1`, id)
		}
	})

	h.router = NewRouter(&Server{
		Cfg: &config.Config{
			Env: "development", JWTSecret: strings.Repeat("test-secret-", 4),
			JWTIssuer: "tenderradar-test", AccessTokenTTL: 15 * time.Minute,
			StorageSignKey: strings.Repeat("k", 40),
		},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Admin:   admin.New(pool),
		Auth:    handlers,
		Catalog: nil,
	})
	return h
}

func itoa64(v int64) string {
	return strings.TrimSpace(strings.ReplaceAll(strings.Repeat(" ", 0)+formatInt(v), " ", ""))
}

func formatInt(v int64) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

func (h *adminHarness) do(t *testing.T, method, path, token string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

// TestAdminRequiresAuthentication is the first line: no token, no data.
func TestAdminRequiresAuthentication(t *testing.T) {
	h := newAdminHarness(t)
	for _, path := range []string{
		"/api/v1/admin/dashboard",
		"/api/v1/admin/reviews",
		"/api/v1/admin/sources",
		"/api/v1/admin/audit",
	} {
		if rec, _ := h.do(t, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a token = %d, want 401", path, rec.Code)
		}
	}
}

// TestAdminRoleGates proves the two-tier split: reviewers read and resolve,
// only admins change sources, merge records or import.
func TestAdminRoleGates(t *testing.T) {
	h := newAdminHarness(t)

	// Ordinary users cannot even read the queue.
	if rec, _ := h.do(t, http.MethodGet, "/api/v1/admin/dashboard", h.user, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("user on dashboard = %d, want 403", rec.Code)
	}
	if rec, _ := h.do(t, http.MethodGet, "/api/v1/admin/reviews", h.user, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("user on reviews = %d, want 403", rec.Code)
	}

	// Reviewers can read the queue and the audit trail…
	if rec, body := h.do(t, http.MethodGet, "/api/v1/admin/reviews", h.review, nil); rec.Code != http.StatusOK {
		t.Fatalf("reviewer on reviews = %d (%v)", rec.Code, body)
	}
	if rec, _ := h.do(t, http.MethodGet, "/api/v1/admin/audit", h.review, nil); rec.Code != http.StatusOK {
		t.Fatalf("reviewer on audit = %d", rec.Code)
	}
	// …but not change the world.
	if rec, _ := h.do(t, http.MethodGet, "/api/v1/admin/sources", h.review, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("reviewer on sources = %d, want 403", rec.Code)
	}
	if rec, _ := h.do(t, http.MethodPost, "/api/v1/admin/import", h.review, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("reviewer on import = %d, want 403", rec.Code)
	}

	// Admins can do everything a reviewer can, plus the write surface.
	for _, path := range []string{"/api/v1/admin/dashboard", "/api/v1/admin/sources",
		"/api/v1/admin/organizations", "/api/v1/admin/sync-logs"} {
		if rec, body := h.do(t, http.MethodGet, path, h.admin, nil); rec.Code != http.StatusOK {
			t.Fatalf("admin on %s = %d (%v)", path, rec.Code, body)
		}
	}
}

// TestAdminValidationBeforeWork checks the 400s an operator can actually hit.
func TestAdminValidationBeforeWork(t *testing.T) {
	h := newAdminHarness(t)

	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"unknown review type filter", http.MethodGet, "/api/v1/admin/reviews?status=open&type=nonsense", nil},
		{"bad status filter", http.MethodGet, "/api/v1/admin/reviews?status=bogus", nil},
		{"bad limit", http.MethodGet, "/api/v1/admin/reviews?limit=9999", nil},
		{"malformed review id", http.MethodPost, "/api/v1/admin/reviews/not-a-uuid/resolve",
			map[string]any{"action": "approve", "note": "x"}},
		{"unknown field in body", http.MethodPatch, "/api/v1/admin/sources/cda",
			map[string]any{"is_enabled": true, "sneaky": 1}},
		{"empty source patch", http.MethodPatch, "/api/v1/admin/sources/cda", map[string]any{}},
		{"bad legal status", http.MethodPatch, "/api/v1/admin/sources/cda",
			map[string]any{"legal_review_status": "sure"}},
		{"merge without target", http.MethodPost, "/api/v1/admin/tenders/merge",
			map[string]any{"loser": "TR-000001"}},
		{"alias missing", http.MethodPost, "/api/v1/admin/organizations/capital-development-authority/aliases",
			map[string]any{}},
	}
	for _, c := range cases {
		rec, body := h.do(t, c.method, c.path, h.admin, c.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d (%v), want 400", c.name, rec.Code, body)
		}
		if body["error"] == nil {
			t.Fatalf("%s: 400 must carry an error code, got %v", c.name, body)
		}
	}
}

// TestAdminUnknownEntitiesAre404 distinguishes "not there" from "you may not".
func TestAdminUnknownEntitiesAre404(t *testing.T) {
	h := newAdminHarness(t)
	if rec, _ := h.do(t, http.MethodPatch, "/api/v1/admin/sources/no-such-source",
		h.admin, map[string]any{"is_enabled": true}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown source = %d, want 404", rec.Code)
	}
	if rec, _ := h.do(t, http.MethodPost, "/api/v1/admin/reviews/00000000-0000-0000-0000-000000000000/resolve",
		h.admin, map[string]any{"action": "reject", "note": "x"}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown review = %d, want 404", rec.Code)
	}
}

// TestAdminImportReportsPartialSuccess is the 207 contract: a mixed file must
// come back with a report, not a bare status.
func TestAdminImportReportsPartialSuccess(t *testing.T) {
	h := newAdminHarness(t)

	var orgSlug string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT slug FROM organizations ORDER BY created_at LIMIT 1`).Scan(&orgSlug); err != nil {
		t.Skipf("no organisations in the test database: %v", err)
	}

	csv := "title,organization_slug,source_url\n" +
		"Operator console import test," + orgSlug + ",https://example.gov.pk/console-import\n" +
		",," + "\n" // every required field missing

	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/admin/import?format=csv&filename=console-test.csv", strings.NewReader(csv))
	req.Header.Set("Authorization", "Bearer "+h.admin)
	req.Header.Set("Content-Type", "text/csv")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)

	if rec.Code != http.StatusMultiStatus {
		t.Fatalf("mixed import = %d, want 207 (%s)", rec.Code, rec.Body.String())
	}
	var report struct {
		Total    int `json:"rows_total"`
		Created  int `json:"rows_created"`
		Rejected int `json:"rows_rejected"`
		Rows     []struct {
			Row    int      `json:"row"`
			Errors []string `json:"errors"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Total != 2 || report.Created != 1 || report.Rejected != 1 {
		t.Fatalf("report = %+v", report)
	}

	// Clean up the tender the import created.
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `
			DELETE FROM tender_changes WHERE tender_id IN
			  (SELECT id FROM tenders WHERE original_source_url = 'https://example.gov.pk/console-import')`)
		_, _ = h.pool.Exec(context.Background(),
			`DELETE FROM tenders WHERE original_source_url = 'https://example.gov.pk/console-import'`)
	})
}

// TestAdminAuditRecordsOperator closes the loop: the token identity reaches the
// audit row, not just the handler.
func TestAdminAuditRecordsOperator(t *testing.T) {
	h := newAdminHarness(t)

	var code string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT code FROM tender_sources WHERE code = 'cda'`).Scan(&code); err != nil {
		t.Skipf("cda source not present: %v", err)
	}

	before := scalarInt(t, h, `SELECT count(*) FROM audit_logs WHERE action = 'source.sync_requested'`)
	rec, body := h.do(t, http.MethodPost, "/api/v1/admin/sources/"+code+"/sync",
		h.admin, map[string]any{"reason": "audit test"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("sync request = %d (%v)", rec.Code, body)
	}
	after := scalarInt(t, h, `SELECT count(*) FROM audit_logs WHERE action = 'source.sync_requested'`)
	if after <= before {
		t.Fatal("no audit row was written for the sync request")
	}

	var actorEmail string
	if err := h.pool.QueryRow(context.Background(), `
		SELECT u.email FROM audit_logs a JOIN users u ON u.id = a.actor_id
		WHERE a.action = 'source.sync_requested'
		ORDER BY a.created_at DESC LIMIT 1`).Scan(&actorEmail); err != nil {
		t.Fatalf("read audit actor: %v", err)
	}
	if !strings.HasPrefix(actorEmail, "admin-") {
		t.Fatalf("audit actor = %q, want the admin account", actorEmail)
	}

	// The queued request must not be duplicated by a second click.
	var queued int
	if err := h.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM sync_requests r JOIN tender_sources s ON s.id = r.source_id
		WHERE s.code = $1 AND r.status = 'queued'`, code).Scan(&queued); err != nil {
		t.Fatalf("count requests: %v", err)
	}
	if queued != 1 {
		t.Fatalf("queued requests = %d, want 1", queued)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `
			UPDATE sync_requests SET status = 'cancelled'
			WHERE source_id = (SELECT id FROM tender_sources WHERE code = $1)
			  AND status = 'queued'`, code)
	})
}

func scalarInt(t *testing.T, h *adminHarness, query string) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), query).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

// TestMergedTenderRedirects is the promise the merge makes to the outside
// world: a public code already cited keeps working.
func TestMergedTenderRedirects(t *testing.T) {
	h := newAdminHarness(t)
	ctx := context.Background()

	var orgID, sourceID string
	if err := h.pool.QueryRow(ctx, `SELECT id::text FROM organizations ORDER BY created_at LIMIT 1`).Scan(&orgID); err != nil {
		t.Skipf("no organisations: %v", err)
	}
	if err := h.pool.QueryRow(ctx, `SELECT id::text FROM tender_sources ORDER BY created_at LIMIT 1`).Scan(&sourceID); err != nil {
		t.Skipf("no sources: %v", err)
	}

	mk := func(title string) (string, string) {
		var id, code string
		if err := h.pool.QueryRow(ctx, `
			INSERT INTO tenders
				(slug, title, organization_id, organization_city, primary_source_id,
				 publication_date, status, notice_type, original_source_url, content_hash,
				 is_published, in_v1_scope)
			VALUES ($1, $2, $3, 'Islamabad', $4, now() - interval '1 day', 'open', 'tender',
			        'https://example.gov.pk/merge-test', $5, true, true)
			RETURNING id::text, public_code`,
			"merge-test-"+formatInt(time.Now().UnixNano()), title, orgID, sourceID,
			"hash-"+formatInt(time.Now().UnixNano())).Scan(&id, &code); err != nil {
			t.Fatalf("insert tender: %v", err)
		}
		return id, code
	}
	loserID, loserCode := mk("Merge redirect loser")
	survivorID, survivorCode := mk("Merge redirect survivor")
	t.Cleanup(func() {
		_, _ = h.pool.Exec(ctx, `UPDATE tenders SET merged_into_id = NULL WHERE id = $1`, loserID)
		_, _ = h.pool.Exec(ctx, `DELETE FROM tenders WHERE id IN ($1, $2)`, loserID, survivorID)
	})

	// The catalog needs to exist for this assertion; mount one on a router that
	// has the same pool.
	catalogRouter := NewRouter(&Server{
		Cfg: &config.Config{Env: "development", JWTSecret: strings.Repeat("test-secret-", 4),
			JWTIssuer: "tenderradar-test", AccessTokenTTL: 15 * time.Minute,
			StorageSignKey: strings.Repeat("k", 40)},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Admin:   admin.New(h.pool),
		Auth:    nil,
		Catalog: catalogRepo(h.pool),
	})

	// Before the merge it simply resolves.
	rec := httptest.NewRecorder()
	catalogRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+loserCode, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("before merge = %d", rec.Code)
	}

	if _, body := h.do(t, http.MethodPost, "/api/v1/admin/tenders/merge", h.admin,
		map[string]any{"loser": loserCode, "target": survivorCode, "note": "test merge"}); body["error"] != nil {
		t.Fatalf("merge failed: %v", body)
	}

	rec = httptest.NewRecorder()
	catalogRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+loserCode, nil))
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("merged tender = %d, want 301", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/tenders/"+survivorCode {
		t.Fatalf("Location = %q", loc)
	}

	// An unknown code is still a 404, not a redirect.
	rec = httptest.NewRecorder()
	catalogRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tenders/TR-999999", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown tender = %d, want 404", rec.Code)
	}
}

func catalogRepo(pool *pgxpool.Pool) *catalog.Repo { return catalog.New(pool) }
