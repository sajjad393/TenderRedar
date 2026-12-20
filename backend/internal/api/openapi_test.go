package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/yaml.v3"

	"github.com/tenderradar/backend/internal/admin"
	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/catalog"
	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/notify"
	"github.com/tenderradar/backend/internal/storage"
)

// Spec §10 "API contract tests". Three failures are worth catching, and they are
// caught in this order of cost:
//
//  1. the router serves something the spec does not describe;
//  2. the spec describes something the router does not serve;
//  3. a live response carries a field the spec does not allow, or misses one it
//     requires.
//
// The third is the one that actually breaks clients: it is what happens when
// somebody adds a field to a struct at 6pm without touching docs/openapi.yaml.

func specPath(t *testing.T) string {
	t.Helper()
	// internal/api -> backend -> tenderradar/docs/openapi.yaml
	return filepath.Join("..", "..", "..", "docs", "openapi.yaml")
}

func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	body, err := os.ReadFile(specPath(t))
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	return doc
}

// specRoutes flattens paths × methods into "METHOD /path" keys.
func specRoutes(t *testing.T, doc map[string]any) map[string]bool {
	t.Helper()
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatal("spec has no paths")
	}
	out := map[string]bool{}
	for path, raw := range paths {
		ops, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("path %s is not a map", path)
		}
		for method := range ops {
			switch strings.ToLower(method) {
			case "get", "post", "put", "patch", "delete", "head", "options":
				out[strings.ToUpper(method)+" "+path] = true
			}
		}
	}
	return out
}

// routerRoutes lists every method/path the router actually serves, using chi's
// own walker so mounted sub-routers keep their full prefix.
func routerRoutes(t *testing.T, h http.Handler) map[string]bool {
	t.Helper()
	r, ok := h.(*chi.Mux)
	if !ok {
		t.Fatalf("router is %T, not *chi.Mux", h)
	}
	out := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		out[strings.ToUpper(method)+" "+normalisePattern(route)] = true
		return nil
	}); err != nil {
		t.Fatalf("walk router: %v", err)
	}
	return out
}

func normalisePattern(p string) string {
	// /files/* and /files/{path} describe the same route.
	if strings.HasSuffix(p, "/*") {
		return strings.TrimSuffix(p, "/*") + "/{path}"
	}
	return p
}

// contractServer builds a router with every optional surface switched on, so the
// coverage test sees the real route table rather than a subset.
func contractServer(t *testing.T) (*Server, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; the contract test needs a migrated database")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	cfg := &config.Config{
		Env:           "test",
		JWTSecret:     strings.Repeat("k", 48),
		JWTIssuer:     "tenderradar-test",
		PublicBaseURL: "https://tenderradar.test",
	}
	issuer, err := auth.NewTokenIssuer(cfg.JWTSecret, cfg.JWTIssuer, 15*60*1e9)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store, err := storage.NewLocal(dir, []byte(strings.Repeat("s", 48)), 8<<20)
	if err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		Cfg:       cfg,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:        fakePinger{},
		Catalog:   catalog.New(pool),
		Admin:     admin.New(pool),
		Auth:      &auth.Handlers{Svc: auth.NewService(auth.NewPgStore(pool), auth.Config{Issuer: issuer})},
		Store:     store,
		Documents: NewDocumentStore(pool),
		// The extraction surface is mounted conditionally too (it needs a storage
		// backend for exports), so it is wired here or its routes would escape
		// the two-way coverage check entirely.
		Extraction: extract.NewService(
			extract.NewStore(pool),
			extract.NewEngine(extract.NewStore(pool), nil, nil, nil),
			nil, store, slog.New(slog.NewTextHandler(io.Discard, nil))),

		// Alert routes only exist when the subscriber surface is wired, which is
		// exactly the kind of conditional mount this test is here to notice.
		Alerts: notify.NewService(pool, slog.New(slog.NewTextHandler(io.Discard, nil)),
			notify.NoopSender{}, nil, "https://tenderradar.test"),
		Build: BuildInfo{Version: "test"},
	}
	return srv, pool
}

// TestSpecAndRouterAgree is the two-way coverage check.
func TestSpecAndRouterAgree(t *testing.T) {
	srv, _ := contractServer(t)
	spec := specRoutes(t, loadSpec(t))
	router := routerRoutes(t, NewRouter(srv))

	// r.Handle and r.Method list a path for every verb, and OpenAPI has no way to
	// say "any method", so these operations are compared as their documented GET.
	anyMethod := map[string]bool{"/metrics": true}

	var undocumented, unimplemented []string
	for route := range router {
		if parts := strings.SplitN(route, " ", 2); anyMethod[parts[1]] {
			route = "GET " + parts[1]
		}
		if !spec[route] {
			undocumented = append(undocumented, route)
		}
	}
	for route := range spec {
		if !router[route] {
			unimplemented = append(unimplemented, route)
		}
	}
	sort.Strings(undocumented)
	sort.Strings(unimplemented)

	if len(undocumented) > 0 {
		t.Errorf("routes served but not documented in docs/openapi.yaml:\n  %s",
			strings.Join(undocumented, "\n  "))
	}
	if len(unimplemented) > 0 {
		t.Errorf("routes documented but not served — the spec is lying to its readers:\n  %s",
			strings.Join(unimplemented, "\n  "))
	}
}

// ---------------------------------------------------------------------------
// response validation
// ---------------------------------------------------------------------------

type validator struct {
	t    *testing.T
	doc  map[string]any
	root map[string]any // components/schemas
}

func newValidator(t *testing.T, doc map[string]any) *validator {
	t.Helper()
	comps, _ := doc["components"].(map[string]any)
	schemas, _ := comps["schemas"].(map[string]any)
	if schemas == nil {
		t.Fatal("spec declares no component schemas")
	}
	return &validator{t: t, doc: doc, root: schemas}
}

func (v *validator) resolve(ref string) map[string]any {
	const prefix = "#/components/schemas/"
	if !strings.HasPrefix(ref, prefix) {
		v.t.Fatalf("unsupported $ref %q", ref)
	}
	name := strings.TrimPrefix(ref, prefix)
	s, ok := v.root[name].(map[string]any)
	if !ok {
		v.t.Fatalf("$ref %q does not exist in the spec", ref)
	}
	return s
}

// check validates value against schema at the given JSON path. It reports every
// mismatch rather than the first, because a struct that changed shape usually
// changed several fields at once.
func (v *validator) check(path string, schema map[string]any, value any) {
	if ref, ok := schema["$ref"].(string); ok {
		v.check(path, v.resolve(ref), value)
		return
	}
	if all, ok := schema["allOf"].([]any); ok {
		for _, part := range all {
			if m, ok := part.(map[string]any); ok {
				v.check(path, m, value)
			}
		}
		return
	}
	if value == nil {
		if nullable, _ := schema["nullable"].(bool); !nullable {
			if _, hasType := schema["type"]; hasType {
				v.t.Errorf("%s: null where the spec allows no null", path)
			}
		}
		return
	}

	switch schema["type"] {
	case "object":
		obj, ok := value.(map[string]any)
		if !ok {
			v.t.Errorf("%s: spec says object, response has %T", path, value)
			return
		}
		props, _ := schema["properties"].(map[string]any)
		if req, ok := schema["required"].([]any); ok {
			for _, r := range req {
				name := fmt.Sprint(r)
				if _, present := obj[name]; !present {
					v.t.Errorf("%s: missing required field %q", path, name)
				}
			}
		}
		// additionalProperties: false is a closed schema; true (or a sub-schema)
		// means free-form keys, which is how count maps are described.
		strict := false
		if b, ok := schema["additionalProperties"].(bool); ok {
			strict = !b
		}
		for key, child := range obj {
			if props != nil {
				if ps, ok := props[key].(map[string]any); ok {
					v.check(joinPath(path, key), ps, child)
					continue
				}
			}
			if _, declared := schema["additionalProperties"].(map[string]any); declared {
				// Free-form map: nothing to check per key.
				continue
			}
			if strict {
				v.t.Errorf("%s: field %q is not in the spec (add it to docs/openapi.yaml)", path, key)
			}
		}
	case "array":
		arr, ok := value.([]any)
		if !ok {
			v.t.Errorf("%s: spec says array, response has %T", path, value)
			return
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range arr {
				v.check(fmt.Sprintf("%s[%d]", path, i), items, item)
			}
		}
	case "integer":
		if _, ok := value.(float64); !ok {
			v.t.Errorf("%s: spec says integer, response has %T (%v)", path, value, value)
		}
	case "number":
		if _, ok := value.(float64); !ok {
			v.t.Errorf("%s: spec says number, response has %T (%v)", path, value, value)
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			v.t.Errorf("%s: spec says boolean, response has %T (%v)", path, value, value)
		}
	case "string":
		if _, ok := value.(string); !ok {
			v.t.Errorf("%s: spec says string, response has %T (%v)", path, value, value)
		}
	}

	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if fmt.Sprint(e) == fmt.Sprint(value) {
				found = true
				break
			}
		}
		if !found {
			v.t.Errorf("%s: %v is not one of the documented values %v", path, value, enum)
		}
	}
}

func joinPath(base, key string) string {
	if base == "" {
		return key
	}
	return base + "." + key
}

// responseSchema pulls the 200 (or 201/202) schema out of an operation.
func (v *validator) responseSchema(route string) map[string]any {
	parts := strings.SplitN(route, " ", 2)
	paths, _ := v.doc["paths"].(map[string]any)
	ops, _ := paths[parts[1]].(map[string]any)
	op, _ := ops[strings.ToLower(parts[0])].(map[string]any)
	responses, _ := op["responses"].(map[string]any)
	for _, code := range []string{"200", "201", "202"} {
		if resp, ok := responses[code].(map[string]any); ok {
			content, _ := resp["content"].(map[string]any)
			media, _ := content["application/json"].(map[string]any)
			if schema, ok := media["schema"].(map[string]any); ok {
				return schema
			}
		}
	}
	return nil
}

// TestPublicResponsesMatchTheSpec hits the endpoints the Next.js site reads and
// validates every byte of the response against the document.
func TestPublicResponsesMatchTheSpec(t *testing.T) {
	srv, pool := contractServer(t)
	doc := loadSpec(t)
	v := newValidator(t, doc)
	h := NewRouter(srv)

	// A code and slug to address real rows with.
	var code, slug, orgSlug string
	if err := pool.QueryRow(context.Background(), `
		SELECT t.public_code, o.slug
		FROM tenders t JOIN organizations o ON o.id = t.organization_id
		WHERE t.is_published ORDER BY t.closing_date NULLS LAST LIMIT 1`).Scan(&code, &orgSlug); err != nil {
		t.Skipf("no published tender in the test database: %v", err)
	}
	slug = code

	cases := []struct{ route, path string }{
		{"GET /api/v1/stats", "/api/v1/stats"},
		{"GET /api/v1/categories", "/api/v1/categories"},
		{"GET /api/v1/sources", "/api/v1/sources"},
		{"GET /api/v1/tenders", "/api/v1/tenders?limit=5"},
		{"GET /api/v1/tenders/{codeOrSlug}", "/api/v1/tenders/" + slug},
		{"GET /api/v1/organizations", "/api/v1/organizations?limit=5"},
		{"GET /api/v1/organizations/{slug}", "/api/v1/organizations/" + orgSlug},
		{"GET /health", "/health"},
		{"GET /api/v1/ping", "/api/v1/ping"},
	}

	for _, c := range cases {
		t.Run(c.route, func(t *testing.T) {
			schema := v.responseSchema(c.route)
			if schema == nil {
				t.Fatalf("%s has no documented JSON response", c.route)
			}
			rec := do(t, h, http.MethodGet, c.path, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d: %s", c.path, rec.Code, rec.Body.String())
			}
			var body any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("%s: response is not JSON: %v", c.path, err)
			}
			v.check(c.route, schema, body)
		})
	}
}

// TestAuthResponsesMatchTheSpec covers the two auth payloads a client decodes.
func TestAuthResponsesMatchTheSpec(t *testing.T) {
	srv, _ := contractServer(t)
	doc := loadSpec(t)
	v := newValidator(t, doc)
	h := NewRouter(srv)

	email := fmt.Sprintf("contract-%d@example.test", os.Getpid())
	body := fmt.Sprintf(`{"email":%q,"password":"ContractPass12345!","full_name":"Contract Test"}`, email)
	rec := do(t, h, http.MethodPost, "/api/v1/auth/register", map[string]string{"Content-Type": "application/json"})
	_ = rec
	rec = postJSONBody(t, h, "/api/v1/auth/register", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register = %d: %s", rec.Code, rec.Body.String())
	}
	var created any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	v.check("POST /api/v1/auth/register", v.responseSchema("POST /api/v1/auth/register"), created)

	rec = postJSONBody(t, h, "/api/v1/auth/login", fmt.Sprintf(`{"email":%q,"password":"ContractPass12345!"}`, email))
	if rec.Code != http.StatusOK {
		t.Fatalf("login = %d: %s", rec.Code, rec.Body.String())
	}
	var pair map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &pair)
	v.check("POST /api/v1/auth/login", v.responseSchema("POST /api/v1/auth/login"), pair)

	// /auth/me with the access token from that login.
	token, _ := pair["access_token"].(string)
	rec = do(t, h, http.MethodGet, "/api/v1/auth/me", map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusOK {
		t.Fatalf("me = %d: %s", rec.Code, rec.Body.String())
	}
	var me any
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	v.check("GET /api/v1/auth/me", v.responseSchema("GET /api/v1/auth/me"), me)

	// The neutral reset response is part of the contract too: clients key off
	// the 202 and must not branch on the body.
	rec = postJSONBody(t, h, "/api/v1/auth/forgot-password", fmt.Sprintf(`{"email":%q}`, email))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("forgot-password = %d: %s", rec.Code, rec.Body.String())
	}
	var forgot any
	_ = json.Unmarshal(rec.Body.Bytes(), &forgot)
	v.check("POST /api/v1/auth/forgot-password", v.responseSchema("POST /api/v1/auth/forgot-password"), forgot)
}

func postJSONBody(t *testing.T, h http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.44:5000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
