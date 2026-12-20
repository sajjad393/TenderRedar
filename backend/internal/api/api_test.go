package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/extract"
)

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

func testServer(db Pinger) *Server {
	return &Server{
		Cfg:   &config.Config{Env: "test", CORSOrigins: []string{"http://localhost:3000"}},
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB:    db,
		Build: BuildInfo{Version: "test", Commit: "deadbeef"},
	}
}

func do(t *testing.T, h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthIsLivenessOnly(t *testing.T) {
	// A dead database must NOT fail liveness, or the orchestrator restarts
	// a perfectly healthy process during a DB blip.
	h := NewRouter(testServer(fakePinger{err: errors.New("db down")}))
	rec := do(t, h, http.MethodGet, "/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/health = %d, want 200", rec.Code)
	}
	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Status != "ok" || body.Version != "test" {
		t.Fatalf("body = %+v", body)
	}
}

func TestReadyReflectsDatabase(t *testing.T) {
	h := NewRouter(testServer(fakePinger{err: errors.New("db down")}))
	if rec := do(t, h, http.MethodGet, "/ready", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/ready with dead db = %d, want 503", rec.Code)
	}

	h = NewRouter(testServer(fakePinger{}))
	if rec := do(t, h, http.MethodGet, "/ready", nil); rec.Code != http.StatusOK {
		t.Fatalf("/ready with live db = %d, want 200", rec.Code)
	}
}

func TestReadyWithoutDatabase(t *testing.T) {
	h := NewRouter(testServer(nil))
	if rec := do(t, h, http.MethodGet, "/ready", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/ready with no db = %d, want 503", rec.Code)
	}
}

func TestRequestIDIsEchoedAndGenerated(t *testing.T) {
	h := NewRouter(testServer(fakePinger{}))

	rec := do(t, h, http.MethodGet, "/api/v1/ping", map[string]string{"X-Request-ID": "abc123"})
	if got := rec.Header().Get("X-Request-ID"); got != "abc123" {
		t.Fatalf("echoed request id = %q", got)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["request_id"] != "abc123" {
		t.Fatalf("handler did not see request id: %v", body)
	}

	rec = do(t, h, http.MethodGet, "/api/v1/ping", nil)
	if rec.Header().Get("X-Request-ID") == "" {
		t.Fatal("expected a generated request id")
	}
}

func TestNotFoundIsJSON(t *testing.T) {
	h := NewRouter(testServer(fakePinger{}))
	rec := do(t, h, http.MethodGet, "/api/v1/nope", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("content type = %q (HTML error pages leak stack traces)", ct)
	}
}

func TestCORSPreflight(t *testing.T) {
	h := NewRouter(testServer(fakePinger{}))

	rec := do(t, h, http.MethodOptions, "/api/v1/ping", map[string]string{"Origin": "http://localhost:3000"})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3000" {
		t.Fatalf("allow-origin = %q", got)
	}

	// An origin outside the allowlist gets no CORS headers
	rec = do(t, h, http.MethodGet, "/api/v1/ping", map[string]string{"Origin": "https://evil.example"})
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin was allowed: %q", got)
	}
}

// TestExportTooLargeMapsToUnprocessable pins the contract the panel relies on:
// an over-cap export is a 422 with the numbers attached, never a 500 and never a
// quiet success.
func TestExportTooLargeMapsToUnprocessable(t *testing.T) {
	s := testServer(fakePinger{})
	rec := httptest.NewRecorder()
	s.writeExtractError(rec, &extract.ExportTooLargeError{Matched: 34081, MaxRows: 20000})

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
	var body struct {
		Error   string `json:"error"`
		Reason  string `json:"reason"`
		Matched int    `json:"matched"`
		MaxRows int    `json:"max_rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	if body.Error != "export_too_large" || body.Matched != 34081 || body.MaxRows != 20000 {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
	if !strings.Contains(body.Reason, "narrow your filters") {
		t.Fatalf("the reason must tell the user what to do: %q", body.Reason)
	}
}
