package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/tenderradar/backend/internal/admin"
	"github.com/tenderradar/backend/internal/auth"
)

// validReviewTypes mirrors the review_type enum in migrations/0001.
var validReviewTypes = set(
	"unknown_organization", "missing_closing_date", "conflicting_reference",
	"duplicate_candidate", "invalid_document_link", "uncertain_status",
	"conflicting_amendment",
)

// MountAdmin registers the operator surface (spec §6.3).
//
// Every route is behind RequireAuth + RequireRole, and every mutation is
// audited by the admin package itself. Reads are open to reviewers; the source
// and import mutations require an admin.
func (s *Server) MountAdmin(r chi.Router) {
	if s.Admin == nil || s.Auth == nil {
		// Without auth or a database there is no operator surface at all: 503 so
		// a misconfigured deployment is obvious instead of mysteriously 404ing.
		r.Route("/admin", func(r chi.Router) {
			r.HandleFunc("/*", func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{
					"error": "unavailable", "reason": "admin surface is not configured",
				})
			})
		})
		return
	}

	r.Route("/admin", func(r chi.Router) {
		// Reading the queue is open to reviewers; changing the world is not.
		r.Group(func(r chi.Router) {
			r.Use(s.Auth.RequireAuth)
			r.Use(auth.RequireRole("reviewer"))
			r.Get("/dashboard", s.handleAdminDashboard)
			r.Get("/reviews", s.handleAdminListReviews)
			r.Get("/audit", s.handleAdminAudit)
			r.Post("/reviews/{id}/resolve", s.handleAdminResolveReview)
			r.Get("/extraction/overview", s.handleAdminExtractionOverview)
			r.Get("/extraction/classifications", s.handleAdminListClassifications)
			r.Post("/extraction/records/{id}/classify", s.handleAdminClassifyRecord)
			r.Post("/extraction/records/{id}/promote", s.handleAdminPromoteRecord)
		})

		r.Group(func(r chi.Router) {
			r.Use(s.Auth.RequireAuth)
			r.Use(auth.RequireRole("admin"))
			r.Get("/sources", s.handleAdminListSources)
			r.Patch("/sources/{code}", s.handleAdminPatchSource)
			r.Post("/sources/{code}/sync", s.handleAdminRequestSync)
			r.Get("/sync-logs", s.handleAdminSyncLogs)
			r.Get("/organizations", s.handleAdminListOrgs)
			r.Patch("/organizations/{slug}", s.handleAdminPatchOrg)
			r.Post("/organizations/{slug}/aliases", s.handleAdminAddAlias)
			r.Delete("/organizations/{slug}/aliases", s.handleAdminRemoveAlias)
			r.Post("/tenders/merge", s.handleAdminMerge)
			r.Post("/import", s.handleAdminImport)
		})
	})
}

// adminActor builds the audit stamp from the authenticated request.
func adminActor(r *http.Request) admin.AuditEntry {
	e := admin.AuditEntry{IPAddress: clientIP(r)}
	if user, ok := auth.UserFrom(r.Context()); ok {
		e.ActorID = user.ID
	}
	return e
}

func clientIP(r *http.Request) string {
	// RealIP middleware has already resolved X-Forwarded-For into RemoteAddr.
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}

// writeAdminError maps the admin package's sentinels onto HTTP status codes so
// callers can branch without parsing prose.
func (s *Server) writeAdminError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, admin.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	case errors.Is(err, admin.ErrInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid_parameter", "reason": strings.TrimPrefix(err.Error(), "admin: invalid: "),
		})
	case errors.Is(err, admin.ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "conflict", "reason": strings.TrimPrefix(err.Error(), "admin: conflict: "),
		})
	default:
		s.Log.Error("admin request failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
	}
}

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

func (s *Server) handleAdminDashboard(w http.ResponseWriter, r *http.Request) {
	d, err := s.Admin.Dashboard(r.Context())
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	// Storage usage belongs to the operator dashboard but lives in the store,
	// not the database.
	if s.Store != nil {
		if files, bytes, usageErr := s.Store.Usage(); usageErr == nil {
			writeJSON(w, http.StatusOK, struct {
				admin.Dashboard
				Storage map[string]any `json:"storage"`
			}{d, map[string]any{"files": files, "bytes": bytes}})
			return
		}
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleAdminListReviews(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	if status == "" {
		status = "open"
	}
	if status != "open" && status != "approved" && status != "rejected" &&
		status != "resolved" && status != "ignored" && status != "any" {
		s.badRequest(w, "status", "must be open, approved, rejected, resolved, ignored or any")
		return
	}
	if status == "any" {
		status = ""
	}
	limit := 100
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			s.badRequest(w, "limit", "must be between 1 and 200")
			return
		}
		limit = n
	}
	// The type is a Postgres enum: passing an unknown value through would
	// surface as a 500 from the cast instead of the client error it is.
	reviewType := strings.TrimSpace(q.Get("type"))
	if reviewType != "" && !validReviewTypes[reviewType] {
		s.badRequest(w, "type", "unknown review type")
		return
	}
	items, err := s.Admin.ListReviews(r.Context(), admin.ReviewFilter{
		Status: status, Type: reviewType, Limit: limit,
	})
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	items, err := s.Admin.AuditTrail(r.Context(), limit)
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

func (s *Server) handleAdminListSources(w http.ResponseWriter, r *http.Request) {
	items, err := s.Admin.ListSources(r.Context())
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

func (s *Server) handleAdminSyncLogs(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	items, err := s.Admin.ListSyncLogs(r.Context(), strings.TrimSpace(r.URL.Query().Get("source")), limit)
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

func (s *Server) handleAdminListOrgs(w http.ResponseWriter, r *http.Request) {
	items, err := s.Admin.ListOrganizations(r.Context())
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// ---------------------------------------------------------------------------
// Mutations
// ---------------------------------------------------------------------------

// adminBody limits how much an operator (or a stolen admin session) can make us
// buffer: a CSV import of 5 000 rows is well under 8 MiB.
const adminBody = 8 << 20

func decodeJSON(w http.ResponseWriter, r *http.Request, into any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, adminBody))
	dec.DisallowUnknownFields() // a typo'd field must not silently do nothing
	if err := dec.Decode(into); err != nil {
		return errors.New("body must be valid JSON with known fields: " + err.Error())
	}
	return nil
}

func (s *Server) handleAdminPatchSource(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")
	var patch admin.SourcePatch
	if err := decodeJSON(w, r, &patch); err != nil {
		s.badRequest(w, "body", err.Error())
		return
	}
	src, err := s.Admin.PatchSource(r.Context(), code, patch, adminActor(r))
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, src)
}

func (s *Server) handleAdminRequestSync(w http.ResponseWriter, r *http.Request) {
	code := chi.URLParam(r, "code")
	var body struct {
		Reason string `json:"reason"`
	}
	// A body is optional here: "sync now" with no explanation is still a
	// legitimate request, so an empty body must not be a 400.
	if r.ContentLength > 0 {
		if err := decodeJSON(w, r, &body); err != nil {
			s.badRequest(w, "body", err.Error())
			return
		}
	}
	id, err := s.Admin.RequestSync(r.Context(), code, body.Reason, adminActor(r))
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{
		"request_id": id, "status": "queued",
		"note": "picked up by the next worker pass",
	})
}

// looksLikeUUID keeps a malformed path parameter from reaching Postgres, where
// it would surface as a 500 instead of the client error it is.
func looksLikeUUID(v string) bool {
	if len(v) != 36 {
		return false
	}
	for i, c := range v {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

func (s *Server) handleAdminResolveReview(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !looksLikeUUID(id) {
		s.badRequest(w, "id", "must be a review id")
		return
	}
	var res admin.Resolution
	if err := decodeJSON(w, r, &res); err != nil {
		s.badRequest(w, "body", err.Error())
		return
	}
	review, err := s.Admin.ResolveReview(r.Context(), id, res, adminActor(r))
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, review)
}

func (s *Server) handleAdminPatchOrg(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	var patch admin.OrgPatch
	if err := decodeJSON(w, r, &patch); err != nil {
		s.badRequest(w, "body", err.Error())
		return
	}
	org, err := s.Admin.PatchOrganization(r.Context(), slug, patch, adminActor(r))
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, org)
}

func (s *Server) handleAdminAddAlias(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	var body struct {
		Alias string `json:"alias"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		s.badRequest(w, "body", err.Error())
		return
	}
	org, err := s.Admin.AddAlias(r.Context(), slug, body.Alias, adminActor(r))
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, org)
}

func (s *Server) handleAdminRemoveAlias(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	alias := r.URL.Query().Get("alias")
	if strings.TrimSpace(alias) == "" {
		s.badRequest(w, "alias", "query parameter alias is required")
		return
	}
	org, err := s.Admin.RemoveAlias(r.Context(), slug, alias, adminActor(r))
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, org)
}

func (s *Server) handleAdminMerge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Loser  string `json:"loser"`  // duplicate that disappears
		Target string `json:"target"` // record that survives
		Note   string `json:"note"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		s.badRequest(w, "body", err.Error())
		return
	}
	if body.Loser == "" || body.Target == "" {
		s.badRequest(w, "body", "loser and target are both required")
		return
	}
	actor := adminActor(r)
	actor.Changes = map[string]any{"note": body.Note}
	out, err := s.Admin.Merge(r.Context(), body.Loser, body.Target, actor)
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminImport(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, adminBody))
	if err != nil {
		s.badRequest(w, "body", "could not read the upload")
		return
	}
	if len(body) == 0 {
		s.badRequest(w, "body", "upload is empty")
		return
	}

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		switch {
		case strings.Contains(format, "json"):
			format = "json"
		case strings.Contains(format, "csv"), strings.Contains(format, "excel"), strings.Contains(format, "text/plain"):
			format = "csv"
		default:
			if len(body) > 0 && (body[0] == '[' || body[0] == '{') {
				format = "json"
			} else {
				format = "csv"
			}
		}
	}

	report, err := s.Admin.Import(r.Context(), body, r.URL.Query().Get("filename"), format, adminActor(r))
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	// A partial import is a 207: the caller must look at the report, not just
	// the status code.
	status := http.StatusCreated
	if report.Rejected > 0 {
		status = http.StatusMultiStatus
	}
	writeJSON(w, status, report)
}
