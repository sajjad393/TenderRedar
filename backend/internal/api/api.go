// Package api wires the HTTP surface. For P0 it exposes liveness, readiness,
// metrics and a versioned ping; the tender/search handlers land in Phase 6.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/tenderradar/backend/internal/admin"
	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/catalog"
	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/notify"
	"github.com/tenderradar/backend/internal/obs"
	"github.com/tenderradar/backend/internal/ratelimit"
	"github.com/tenderradar/backend/internal/storage"
)

// Pinger is the minimal database contract /ready needs.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Server bundles the dependencies the router closes over.
type Server struct {
	Cfg        *config.Config
	Log        *slog.Logger
	DB         Pinger
	Auth       *auth.Handlers     // nil disables the auth routes (keeps tests light)
	Catalog    *catalog.Repo      // nil disables the public read routes
	Admin      *admin.Repo        // nil disables the operator surface (needs Auth)
	Alerts     *notify.Service    // nil disables saved tenders and alerts
	Extraction *extract.Service   // nil disables "My Extracted Data" and admin extraction
	Documents  documentStore      // nil disables the document download route
	Store      storage.Store      // nil disables the document download route
	Limiter    *ratelimit.Limiter // nil = unlimited (bare development run)
	Build      BuildInfo

	start time.Time
}

// limit applies a rate-limit tier, letting first-party requests through. The
// Next server renders every page by calling this API from one address; without
// an exemption the whole site would consume a single visitor's budget and start
// answering "the catalogue is unavailable" to everyone.
func (s *Server) limit(t ratelimit.Tier, trustForwarded bool) func(http.Handler) http.Handler {
	limited := s.Limiter.Middleware(t, trustForwarded)
	secret := []byte(s.Cfg.InternalAPIToken)
	if len(secret) == 0 {
		return limited
	}
	return func(next http.Handler) http.Handler {
		limitedNext := limited(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := []byte(r.Header.Get("X-Internal-Token"))
			if len(got) == len(secret) && subtle.ConstantTimeCompare(got, secret) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			limitedNext.ServeHTTP(w, r)
		})
	}
}

// BuildInfo is stamped at build time via -ldflags.
type BuildInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// NewRouter builds the full middleware chain and route table.
func NewRouter(s *Server) http.Handler {
	s.start = time.Now()
	r := chi.NewRouter()

	r.Use(middleware.RealIP)
	r.Use(obs.Middleware(s.Log))
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(30 * time.Second))
	if len(s.Cfg.CORSOrigins) > 0 {
		r.Use(cors(s.Cfg.CORSOrigins))
	}

	// -- operational (never behind auth, never rate limited) --
	r.Get("/health", s.handleHealth)
	r.Get("/ready", s.handleReady)
	r.Handle("/metrics", promhttp.Handler())

	// -- public API --
	// Three budgets, because the endpoints do not cost the same thing: reading
	// a cached catalogue listing is cheap, guessing a password is not.
	public := ratelimit.Tier{Name: "public", Limit: s.Cfg.RateLimitPublicRPM}
	authTier := ratelimit.Tier{Name: "auth", Limit: s.Cfg.RateLimitAuthRPM}
	adminTier := ratelimit.Tier{Name: "admin", Limit: s.Cfg.RateLimitAdminRPM}
	trustFwd := s.Cfg.RateLimitTrustForwarded

	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/ping", s.handlePing)
		// Spec §7 lists health under /api/v1 as well; keep the root one for
		// load balancers and this alias for API clients.
		r.Get("/health", s.handleHealth)
		r.Get("/ready", s.handleReady)
		r.Group(func(r chi.Router) {
			r.Use(s.limit(public, trustFwd))
			s.MountCatalog(r)
			s.MountDocuments(r)
		})

		r.Group(func(r chi.Router) {
			r.Use(s.limit(adminTier, trustFwd))
			s.MountAdmin(r)
		})

		// Subscriber surface: saved tenders, alert preferences and the two
		// session-less endpoints (unsubscribe, provider webhook). The auth tier
		// is the right budget: these are per-user writes, not page reads.
		r.Group(func(r chi.Router) {
			r.Use(s.limit(authTier, trustFwd))
			s.MountAlerts(r)
			// "My Extracted Data": website registration, datasets, exports. Same
			// tier as the other per-user writes.
			s.MountExtract(r)
		})

		if s.Auth != nil {
			// CSRF double-submit guards cookie-authenticated mutations; the
			// cookie is issued by the web app on first load.
			r.Group(func(r chi.Router) {
				r.Use(s.limit(authTier, trustFwd))
				r.Use(auth.RequireCSRF("tr_csrf"))
				r.Route("/auth", s.Auth.Mount)
			})
		}
		r.NotFound(s.notFound)
	})

	// Signed document downloads (spec §5.4). Root-level by design.
	s.MountFiles(r)

	r.NotFound(s.notFound)
	return r
}

type healthResponse struct {
	Status  string `json:"status"`
	Uptime  string `json:"uptime"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, healthResponse{
		Status:  "ok",
		Uptime:  time.Since(s.start).Round(time.Second).String(),
		Version: s.Build.Version,
		Commit:  s.Build.Commit,
	})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	if s.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "unavailable", "reason": "database not configured",
		})
		return
	}
	if err := s.DB.Ping(ctx); err != nil {
		s.Log.Error("readiness failed", "err", err, "request_id", obs.RequestIDFrom(ctx))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "unavailable", "reason": "database unreachable",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"message":    "pong",
		"request_id": obs.RequestIDFrom(r.Context()),
	})
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, map[string]string{
		"error": "not_found",
		"path":  r.URL.Path,
	})
}

// writeJSON is the single response writer: consistent content type and
// no HTML error pages leaking framework details.
// writeError is the error shape the web app and the admin console both render.
func (s *Server) writeError(w http.ResponseWriter, code int, kind, message string) {
	writeJSON(w, code, map[string]string{"error": kind, "message": message})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// cors allows the Next.js origin during local development and the public
// site in production. Credentials are allowed because refresh tokens live in
// an HttpOnly cookie.
func cors(origins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]bool, len(origins))
	for _, o := range origins {
		allowed[o] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin != "" && allowed[origin] {
				h := w.Header()
				h.Set("Access-Control-Allow-Origin", origin)
				h.Set("Vary", "Origin")
				h.Set("Access-Control-Allow-Credentials", "true")
				h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Request-ID")
				h.Set("Access-Control-Max-Age", "600")
			}
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
