package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

func newTestHandlers(t *testing.T) (*Handlers, *fakeStore) {
	t.Helper()
	svc, store := newTestService(t)
	return &Handlers{Svc: svc, Cookie: DefaultCookieConfig(false)}, store
}

func testRouter(h *Handlers) http.Handler {
	r := chi.NewRouter()
	r.Route("/api/v1/auth", h.Mount)
	return r
}

func postJSON(t *testing.T, h http.Handler, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.9:4141"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHTTPRegisterLoginRefrehLogout(t *testing.T) {
	h, _ := newTestHandlers(t)
	r := testRouter(h)

	rec := postJSON(t, r, "/api/v1/auth/register", `{"email":"web@example.com","password":"a-strong-password","full_name":"Web User"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register = %d %s", rec.Code, rec.Body)
	}

	rec = postJSON(t, r, "/api/v1/auth/login", `{"email":"web@example.com","password":"a-strong-password"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d %s", rec.Code, rec.Body)
	}
	var login map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &login); err != nil {
		t.Fatal(err)
	}
	access, _ := login["access_token"].(string)
	if access == "" {
		t.Fatal("no access token in login response")
	}
	if _, ok := login["refresh_token"]; ok {
		t.Fatal("refresh token must not be in the JSON body when it is a cookie")
	}

	// The refresh cookie must be HttpOnly + SameSite=Lax + scoped to /auth.
	cookies := rec.Result().Cookies()
	var refresh *http.Cookie
	for _, c := range cookies {
		if c.Name == "tr_refresh" {
			refresh = c
		}
	}
	if refresh == nil {
		t.Fatal("no refresh cookie set")
	}
	if !refresh.HttpOnly {
		t.Fatal("refresh cookie is not HttpOnly")
	}
	if refresh.SameSite != http.SameSiteLaxMode {
		t.Fatalf("SameSite = %v, want Lax", refresh.SameSite)
	}
	if refresh.Path != "/api/v1/auth" {
		t.Fatalf("cookie path = %q", refresh.Path)
	}

	// /me with the bearer token
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("/me = %d %s", rec2.Code, rec2.Body)
	}

	// /me without a token
	req = httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, req)
	if rec3.Code != http.StatusUnauthorized {
		t.Fatalf("/me anonymous = %d, want 401", rec3.Code)
	}

	// refresh via cookie
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	req.AddCookie(refresh)
	rec4 := httptest.NewRecorder()
	r.ServeHTTP(rec4, req)
	if rec4.Code != http.StatusOK {
		t.Fatalf("refresh = %d %s", rec4.Code, rec4.Body)
	}

	// logout clears the cookie
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.AddCookie(refresh)
	rec5 := httptest.NewRecorder()
	r.ServeHTTP(rec5, req)
	if rec5.Code != http.StatusOK {
		t.Fatalf("logout = %d", rec5.Code)
	}
	for _, c := range rec5.Result().Cookies() {
		if c.Name == "tr_refresh" && c.MaxAge != -1 {
			t.Fatal("logout did not expire the refresh cookie")
		}
	}
}

func TestHTTPBadJSONAndWrongPassword(t *testing.T) {
	h, _ := newTestHandlers(t)
	r := testRouter(h)

	if rec := postJSON(t, r, "/api/v1/auth/login", `{nope`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json = %d, want 400", rec.Code)
	}
	if rec := postJSON(t, r, "/api/v1/auth/login", `{"email":"x@example.com","password":"whatever-long"}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d, want 401", rec.Code)
	}
}

func TestRBAC(t *testing.T) {
	h, store := newTestHandlers(t)
	r := chi.NewRouter()
	r.Route("/api/v1/auth", h.Mount)

	if _, err := store.CreateUser(nil, "admin@example.com", "x", ""); err != nil {
		t.Fatal(err)
	}
	u := store.users["admin@example.com"]
	u.Role = "admin"
	store.users[u.Email] = u
	store.byID[u.ID] = u

	access, err := h.Svc.cfg.Issuer.Issue(u.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}

	protected := chi.NewRouter()
	protected.Use(h.RequireAuth, RequireRole("reviewer"))
	protected.Get("/admin", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })

	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin (implies reviewer) = %d, want 200", rec.Code)
	}

	// A plain user is refused
	plain, _ := store.CreateUser(nil, "user@example.com", "x", "")
	userToken, _ := h.Svc.cfg.Issuer.Issue(plain.ID, "user")
	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Authorization", "Bearer "+userToken)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("plain user = %d, want 403", rec.Code)
	}
}

func TestCSRF(t *testing.T) {
	mw := RequireCSRF("tr_csrf")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	h := mw(next)

	// GET is never challenged
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET = %d", rec.Code)
	}

	// POST without a session cookie: allowed (first login)
	req = httptest.NewRequest(http.MethodPost, "/x", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST without cookie = %d", rec.Code)
	}

	// POST with a cookie but no matching header: blocked
	req = httptest.NewRequest(http.MethodPost, "/x", nil)
	req.AddCookie(&http.Cookie{Name: "tr_csrf", Value: "token-value"})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST with cookie + no header = %d, want 403", rec.Code)
	}

	// POST with matching header: allowed
	req = httptest.NewRequest(http.MethodPost, "/x", nil)
	req.AddCookie(&http.Cookie{Name: "tr_csrf", Value: "token-value"})
	req.Header.Set("X-CSRF-Token", "token-value")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST with matching header = %d", rec.Code)
	}
}

func TestThrottleReturns429(t *testing.T) {
	h, _ := newTestHandlers(t)
	r := testRouter(h)
	if _, err := h.Svc.store.CreateUser(nil, "t@example.com", mustHash(t, "a-strong-password"), ""); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < h.Svc.cfg.MaxFailures+1; i++ {
		postJSON(t, r, "/api/v1/auth/login", `{"email":"t@example.com","password":"wrong-password-x"}`, nil)
	}
	rec := postJSON(t, r, "/api/v1/auth/login", `{"email":"t@example.com","password":"a-strong-password"}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled login = %d, want 429", rec.Code)
	}
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := HashPassword(pw, Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}, cryptoRandFill)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

var _ = time.Minute
