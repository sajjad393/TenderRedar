package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/notify"
)

// alertsHarness is the admin harness plus the subscriber surface: real auth, a
// real database and a recorder instead of SMTP, so the assertions can look at
// what would have been mailed.
func newAlertsHarness(t *testing.T) (*adminHarness, *notify.Service) {
	t.Helper()
	return newAlertsHarnessWith(t, nil)
}

// newAlertsHarnessWith exists because one test needs the webhook secret set and
// the rest do not; the router is rebuilt with whatever config the caller wants.
func newAlertsHarnessWith(t *testing.T, tweak func(*config.Config)) (*adminHarness, *notify.Service) {
	t.Helper()
	h := newAdminHarness(t)
	svc := notify.NewService(h.pool, slog.New(slog.NewTextHandler(io.Discard, nil)),
		recordingSender{}, notify.NewTokenSigner(strings.Repeat("unsub-secret-", 4), time.Hour),
		"https://tenderradar.test")

	cfg := &config.Config{
		Env: "development", JWTSecret: strings.Repeat("test-secret-", 4),
		JWTIssuer: "tenderradar-test", AccessTokenTTL: 15 * time.Minute,
		StorageSignKey: strings.Repeat("k", 40),
	}
	if tweak != nil {
		tweak(cfg)
	}

	h.router = NewRouter(&Server{
		Cfg: cfg,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Auth: &auth.Handlers{
			Svc: auth.NewService(auth.NewPgStore(h.pool),
				auth.Config{Issuer: testIssuer(t), RefreshTTL: time.Hour}),
			Cookie: auth.DefaultCookieConfig(false),
		},
		Alerts: svc,
	})
	return h, svc
}

// testIssuer rebuilds the token issuer the harness authenticated with.
func testIssuer(t *testing.T) *auth.TokenIssuer {
	t.Helper()
	issuer, err := auth.NewTokenIssuer(strings.Repeat("test-secret-", 4), "tenderradar-test", 15*time.Minute)
	if err != nil {
		t.Fatalf("issuer: %v", err)
	}
	return issuer
}

// recordingSender satisfies notify.Sender without opening a socket.
type recordingSender struct{}

func (recordingSender) Send(context.Context, notify.Message) (string, error) {
	return "<recorded@tenderradar.test>", nil
}

func (recordingSender) Describe() string { return "recording" }
func (recordingSender) Enabled() bool    { return true }

func TestSavedTenderEndpoints(t *testing.T) {
	h, _ := newAlertsHarness(t)

	var code string
	if err := h.pool.QueryRow(context.Background(), `
		SELECT public_code FROM tenders
		WHERE is_published AND merged_into_id IS NULL LIMIT 1`).Scan(&code); err != nil {
		t.Skipf("no tenders: %v", err)
	}

	// Unauthenticated: no data, no state change.
	rec, _ := h.do(t, "GET", "/api/v1/me/saved", "", nil)
	if rec.Code != 401 {
		t.Fatalf("unauthenticated GET /me/saved = %d, want 401", rec.Code)
	}
	rec, _ = h.do(t, "PUT", "/api/v1/me/saved/"+code, "", nil)
	if rec.Code != 401 {
		t.Fatalf("unauthenticated PUT = %d, want 401", rec.Code)
	}

	rec, body := h.do(t, "PUT", "/api/v1/me/saved/"+code, h.user, nil)
	if rec.Code != 201 {
		t.Fatalf("PUT = %d (%v), want 201", rec.Code, body)
	}

	// Saving again is 200, not an error and not a duplicate.
	rec, _ = h.do(t, "PUT", "/api/v1/me/saved/"+code, h.user, nil)
	if rec.Code != 200 {
		t.Fatalf("second PUT = %d, want 200", rec.Code)
	}

	rec, body = h.do(t, "GET", "/api/v1/me/saved", h.user, nil)
	if rec.Code != 200 {
		t.Fatalf("GET = %d", rec.Code)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("saved items = %d, want 1 (%v)", len(items), body)
	}

	// An unknown code is a 404, not a silent no-op.
	rec, _ = h.do(t, "PUT", "/api/v1/me/saved/TR-999999", h.user, nil)
	if rec.Code != 404 {
		t.Fatalf("PUT unknown code = %d, want 404", rec.Code)
	}

	rec, _ = h.do(t, "DELETE", "/api/v1/me/saved/"+code, h.user, nil)
	if rec.Code != 204 {
		t.Fatalf("DELETE = %d, want 204", rec.Code)
	}
	rec, _ = h.do(t, "DELETE", "/api/v1/me/saved/"+code, h.user, nil)
	if rec.Code != 404 {
		t.Fatalf("second DELETE = %d, want 404", rec.Code)
	}
}

func TestPreferencesEndpoints(t *testing.T) {
	h, _ := newAlertsHarness(t)

	rec, body := h.do(t, "GET", "/api/v1/me/preferences", h.user, nil)
	if rec.Code != 200 {
		t.Fatalf("GET = %d (%v)", rec.Code, body)
	}
	pref, _ := body["preference"].(map[string]any)
	if pref["digest_cadence"] != "daily" {
		t.Fatalf("default cadence = %v, want daily", pref["digest_cadence"])
	}
	if pref["has_criteria"] != false {
		t.Fatalf("a fresh account should have no criteria: %v", pref)
	}

	// Save a real rule.
	rec, body = h.do(t, "PUT", "/api/v1/me/preferences", h.user, map[string]any{
		"keywords":       []string{"water", "drainage", "water"},
		"hq_cities":      []string{"Islamabad"},
		"digest_cadence": "weekly",
	})
	if rec.Code != 200 {
		t.Fatalf("PUT = %d (%v)", rec.Code, body)
	}
	pref, _ = body["preference"].(map[string]any)
	if pref["digest_cadence"] != "weekly" {
		t.Fatalf("cadence = %v", pref["digest_cadence"])
	}
	keywords, _ := pref["keywords"].([]any)
	if len(keywords) != 2 {
		t.Fatalf("keywords = %v, want the duplicate dropped", keywords)
	}
	if pref["has_criteria"] != true {
		t.Fatal("has_criteria should be true after saving a rule")
	}

	// Validation: a bad cadence, a bad city, an unknown category, a wall of keywords.
	for name, body := range map[string]map[string]any{
		"cadence":  {"digest_cadence": "hourly"},
		"city":     {"hq_cities": []string{"Karachi"}},
		"category": {"category_ids": []string{"00000000-0000-4000-8000-000000000000"}},
		"keywords": {"keywords": []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j",
			"k", "l", "m", "n", "o", "p", "q", "r", "s", "t", "u"}},
	} {
		rec, _ := h.do(t, "PUT", "/api/v1/me/preferences", h.user, body)
		if rec.Code != 400 {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}

	// The test-digest button refuses when nothing is selected, and says why.
	h.do(t, "PUT", "/api/v1/me/preferences", h.user, map[string]any{
		"keywords": []string{}, "hq_cities": []string{}, "digest_cadence": "daily",
	})
	rec, _ = h.do(t, "POST", "/api/v1/me/preferences/test", h.user, nil)
	if rec.Code != 400 {
		t.Fatalf("test digest without criteria = %d, want 400", rec.Code)
	}
}

func TestUnsubscribeEndpointNeedsOnlyTheToken(t *testing.T) {
	h, svc := newAlertsHarness(t)

	var city string
	if err := h.pool.QueryRow(context.Background(), `
		SELECT organization_city::text FROM tenders WHERE is_published LIMIT 1`).Scan(&city); err != nil {
		t.Skipf("no tenders: %v", err)
	}
	rec, body := h.do(t, "PUT", "/api/v1/me/preferences", h.user, map[string]any{
		"hq_cities": []string{city}, "digest_cadence": "daily",
	})
	if rec.Code != 200 {
		t.Fatalf("save preferences = %d (%v)", rec.Code, body)
	}

	// Read the token straight from the service, the way an email would carry it.
	var userID string
	if err := h.pool.QueryRow(context.Background(), `
		SELECT user_id::text FROM notification_preferences ORDER BY created_at DESC LIMIT 1`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	pref, err := svc.Preferences(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	token, err := svc.Token.Sign(pref.ID)
	if err != nil {
		t.Fatal(err)
	}

	// No Authorization header at all: this is a browser following a link in an
	// email, possibly months later, with no session.
	rec, body = h.do(t, "POST", "/api/v1/unsubscribe", "", map[string]any{"token": token})
	if rec.Code != 200 {
		t.Fatalf("unsubscribe = %d (%v), want 200", rec.Code, body)
	}
	if body["unsubscribed"] != true {
		t.Fatalf("body = %v", body)
	}

	// The preview endpoint tells the page what it is about to do.
	rec, body = h.do(t, "GET", "/api/v1/unsubscribe/"+token, "", nil)
	if rec.Code != 200 {
		t.Fatalf("info = %d", rec.Code)
	}
	if body["already_disabled"] != true {
		t.Fatalf("already_disabled = %v", body["already_disabled"])
	}

	// A forged token is a 404, not a 500 and not a silent success.
	rec, _ = h.do(t, "POST", "/api/v1/unsubscribe", "", map[string]any{"token": "forged.tokens.here"})
	if rec.Code != 404 {
		t.Fatalf("forged token = %d, want 404", rec.Code)
	}
}

// TestEmailEventWebhook covers §9.5's intake: the provider has no session, so
// the shared secret is the only authentication, and a bounce must suppress.
func TestEmailEventWebhook(t *testing.T) {
	const secret = "test-webhook-secret-0123456789abcdef"
	h, _ := newAlertsHarnessWith(t, func(c *config.Config) { c.InternalAPIToken = secret })

	address := fmt.Sprintf("bounce-%d@example.test", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM email_suppressions WHERE email = $1`, address)
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM email_events WHERE email = $1`, address)
	})

	// No secret, wrong secret: both refused before anything is recorded.
	if rec, _ := h.do(t, "POST", "/api/v1/email/events", "",
		map[string]any{"email": address, "event": "bounce"}); rec.Code != 401 {
		t.Fatalf("no secret = %d, want 401", rec.Code)
	}
	req, _ := http.NewRequest("POST", "/api/v1/email/events",
		strings.NewReader(`{"email":"`+address+`","event":"bounce"}`))
	req.Header.Set("X-Webhook-Token", "wrong")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("wrong secret = %d, want 401", rec.Code)
	}

	// The real call.
	req, _ = http.NewRequest("POST", "/api/v1/email/events",
		strings.NewReader(`{"email":"`+address+`","event":"bounce","provider_id":"evt-9"}`))
	req.Header.Set("X-Webhook-Token", secret)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("webhook = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["action"] != "suppressed" {
		t.Fatalf("action = %v, want suppressed", body["action"])
	}

	var suppressed bool
	if err := h.pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM email_suppressions WHERE email = $1)`, address).Scan(&suppressed); err != nil {
		t.Fatal(err)
	}
	if !suppressed {
		t.Fatal("the bounced address was not suppressed")
	}

	// A replayed webhook is idempotent, not an error.
	req, _ = http.NewRequest("POST", "/api/v1/email/events",
		strings.NewReader(`{"email":"`+address+`","event":"bounce","provider_id":"evt-9"}`))
	req.Header.Set("X-Webhook-Token", secret)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("replay = %d, want 200", rec.Code)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["action"] != "duplicate" {
		t.Fatalf("replay action = %v, want duplicate", body["action"])
	}

	// An unknown event type is rejected rather than stored as noise.
	req, _ = http.NewRequest("POST", "/api/v1/email/events",
		strings.NewReader(`{"email":"`+address+`","event":"clicked"}`))
	req.Header.Set("X-Webhook-Token", secret)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("unknown event = %d, want 400", rec.Code)
	}
}
