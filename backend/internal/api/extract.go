package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/extract"
)

// MountExtract adds the "My Extracted Data" surface.
//
// Every route is scoped to the authenticated owner: the store's queries carry
// owner_id in the WHERE clause rather than filtering in Go, so a guessed id
// cannot reach another user's dataset. Writes are cookie-authenticated, so they
// sit behind the same CSRF check as the rest of /me.
func (s *Server) MountExtract(r chi.Router) {
	if s.Extraction == nil {
		return
	}
	r.Route("/me", func(r chi.Router) {
		// requireUser is the same guard the alert routes use: authenticated and
		// not deactivated. CSRF is added for depth — these are cookie-session
		// writes, and the middleware is a no-op for a server-to-server call that
		// carries only a bearer token.
		r.Use(s.requireUser)
		r.Use(auth.RequireCSRF("tr_csrf"))

		r.Get("/dashboard", s.handleExtractDashboard)

		r.Get("/sites", s.handleListSites)
		r.Post("/sites", s.handleCreateSite)
		r.Get("/sites/{id}", s.handleGetSite)
		r.Patch("/sites/{id}", s.handlePatchSite)
		r.Delete("/sites/{id}", s.handleDeleteSite)
		r.Post("/sites/{id}/pause", s.handlePauseSite)
		r.Post("/sites/{id}/resume", s.handleResumeSite)
		r.Post("/sites/{id}/inspect", s.handleInspect)
		r.Get("/sites/{id}/targets", s.handleListTargets)
		r.Post("/sites/{id}/targets", s.handleCreateTarget)

		r.Patch("/targets/{tid}", s.handlePatchTarget)
		r.Delete("/targets/{tid}", s.handleDeleteTarget)
		r.Post("/targets/{tid}/test", s.handleTestTarget)
		r.Post("/targets/{tid}/approve", s.handleApproveTarget)
		r.Post("/targets/{tid}/run", s.handleRunTarget)

		r.Get("/records", s.handleListExtractRecords)
		r.Get("/records/{rid}", s.handleGetExtractRecord)
		r.Get("/records/{rid}/changes", s.handleRecordChanges)
		r.Get("/fields", s.handleFieldNames)

		r.Get("/jobs", s.handleListJobs)
		r.Get("/jobs/{jid}/logs", s.handleJobLogs)
		r.Post("/jobs/{jid}/cancel", s.handleCancelJob)

		r.Post("/exports", s.handleCreateExport)
		r.Get("/exports", s.handleListExports)
		r.Get("/exports/{eid}/download", s.handleDownloadExport)
	})
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func (s *Server) writeExtractError(w http.ResponseWriter, err error) {
	var tooLarge *extract.ExportTooLargeError
	switch {
	case errors.As(err, &tooLarge):
		// 422, not 500: the request is well-formed, the filters are just too broad.
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":    "export_too_large",
			"reason":   reasonOf(err, extract.ErrExportTooLarge),
			"matched":  tooLarge.Matched,
			"max_rows": tooLarge.MaxRows,
		})
	case errors.Is(err, extract.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	case errors.Is(err, extract.ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
	case errors.Is(err, extract.ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "conflict", "reason": reasonOf(err, extract.ErrConflict),
		})
	case errors.Is(err, extract.ErrInvalid), errors.Is(err, extract.ErrNoItems),
		errors.Is(err, extract.ErrNeedsRenderer):
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid_request", "reason": reasonOf(err, extract.ErrInvalid),
		})
	default:
		var netErr interface{ Timeout() bool }
		if errors.As(err, &netErr) {
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error": "fetch_failed", "reason": err.Error(),
			})
			return
		}
		s.Log.Error("extraction request failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error"})
	}
}

func reasonOf(err error, sentinel error) string {
	msg := err.Error()
	for _, prefix := range []string{sentinel.Error() + ": "} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	return msg
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("body: %w", err)
	}
	return nil
}

func queryInt(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// ---------------------------------------------------------------------------
// dashboard
// ---------------------------------------------------------------------------

func (s *Server) handleExtractDashboard(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	d, err := s.Extraction.Store.Dashboard(r.Context(), user.ID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// ---------------------------------------------------------------------------
// sites
// ---------------------------------------------------------------------------

func (s *Server) handleListSites(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	sites, err := s.Extraction.Store.ListSites(r.Context(), user.ID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if sites == nil {
		sites = []extract.Site{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sites": sites})
}

func (s *Server) handleCreateSite(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var in extract.RegisterInput
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "reason": err.Error()})
		return
	}
	site, err := s.Extraction.RegisterSite(r.Context(), user.ID, in)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, site)
}

func (s *Server) handleGetSite(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	site, err := s.Extraction.Store.GetSite(r.Context(), user.ID, chi.URLParam(r, "id"))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	targets, err := s.Extraction.Store.ListTargets(r.Context(), user.ID, site.ID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if targets == nil {
		targets = []extract.Target{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"site": site, "targets": targets})
}

func (s *Server) handlePatchSite(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var in struct {
		Name                *string `json:"name"`
		CategoryHint        *string `json:"category_hint"`
		Notes               *string `json:"notes"`
		Status              *string `json:"status"`
		PollIntervalMinutes *int    `json:"poll_interval_minutes"`
		MaxPagesPerJob      *int    `json:"max_pages_per_job"`
		RequestDelaySeconds *int    `json:"request_delay_seconds"`
		RateLimitRPM        *int    `json:"rate_limit_rpm"`
		RespectRobots       *bool   `json:"respect_robots"`
	}
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "reason": err.Error()})
		return
	}
	if in.Status != nil {
		switch *in.Status {
		case "draft", "ready", "active", "paused", "blocked", "failed":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_parameter", "field": "status"})
			return
		}
	}
	if in.CategoryHint != nil && !extract.IsValidCategory(*in.CategoryHint) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_parameter", "field": "category_hint"})
		return
	}
	site, err := s.Extraction.Store.UpdateSite(r.Context(), user.ID, chi.URLParam(r, "id"), extract.SitePatch{
		Name: in.Name, CategoryHint: in.CategoryHint, Notes: in.Notes, Status: in.Status,
		PollIntervalMinutes: in.PollIntervalMinutes, MaxPagesPerJob: in.MaxPagesPerJob,
		RequestDelaySeconds: in.RequestDelaySeconds, RateLimitRPM: in.RateLimitRPM,
		RespectRobots: in.RespectRobots,
	})
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, site)
}

func (s *Server) handleDeleteSite(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	if err := s.Extraction.Store.DeleteSite(r.Context(), user.ID, chi.URLParam(r, "id")); err != nil {
		s.writeExtractError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setSiteStatus(w http.ResponseWriter, r *http.Request, status string) {
	user, _ := auth.UserFrom(r.Context())
	site, err := s.Extraction.Store.UpdateSite(r.Context(), user.ID, chi.URLParam(r, "id"),
		extract.SitePatch{Status: &status})
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, site)
}

func (s *Server) handlePauseSite(w http.ResponseWriter, r *http.Request) {
	s.setSiteStatus(w, r, "paused")
}

func (s *Server) handleResumeSite(w http.ResponseWriter, r *http.Request) {
	s.setSiteStatus(w, r, "active")
}

func (s *Server) handleInspect(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var in struct {
		URL string `json:"url"`
	}
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "reason": err.Error()})
		return
	}
	sug, err := s.Extraction.Inspect(r.Context(), user.ID, chi.URLParam(r, "id"), in.URL)
	if err != nil {
		// Suggestions gathered before the failure are still useful; return them
		// alongside the error so the UI can show what was found.
		if len(sug.Notes) > 0 || len(sug.Warnings) > 0 {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error": "inspection_failed", "reason": reasonOf(err, extract.ErrInvalid),
				"partial": sug,
			})
			return
		}
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sug)
}

// ---------------------------------------------------------------------------
// targets
// ---------------------------------------------------------------------------

func (s *Server) handleListTargets(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	targets, err := s.Extraction.Store.ListTargets(r.Context(), user.ID, chi.URLParam(r, "id"))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if targets == nil {
		targets = []extract.Target{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"targets": targets})
}

func (s *Server) handleCreateTarget(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var in extract.TargetInput
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "reason": err.Error()})
		return
	}
	target, err := s.Extraction.AddTarget(r.Context(), user.ID, chi.URLParam(r, "id"), in)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, target)
}

func (s *Server) handlePatchTarget(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var in extract.TargetInput
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "reason": err.Error()})
		return
	}
	target, err := s.Extraction.Store.UpdateTarget(r.Context(), user.ID, chi.URLParam(r, "tid"),
		extract.Target{Label: in.Label, URL: in.URL, Method: in.Method, Config: derefConfig(in.Config)})
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, target)
}

func derefConfig(c *extract.Config) extract.Config {
	if c == nil {
		return extract.Config{}
	}
	return *c
}

func (s *Server) handleDeleteTarget(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	if err := s.Extraction.Store.DeleteTarget(r.Context(), user.ID, chi.URLParam(r, "tid")); err != nil {
		s.writeExtractError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestTarget(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	limit := queryInt(r, "limit", 10)
	res, target, err := s.Extraction.TestExtract(r.Context(), user.ID, chi.URLParam(r, "tid"), limit)
	if err != nil && len(res.Items) == 0 {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"target":   target,
		"items":    res.Items,
		"pages":    res.Pages,
		"seen":     res.Seen,
		"warnings": res.Warnings,
		"notice":   "test runs are not stored; approve the configuration to start collecting",
	})
}

func (s *Server) handleApproveTarget(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	target, err := s.Extraction.Store.ApproveTarget(r.Context(), user.ID,
		chi.URLParam(r, "tid"), user.ID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, target)
}

func (s *Server) handleRunTarget(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	targetID := chi.URLParam(r, "tid")
	target, err := s.Extraction.Store.GetTargetByID(r.Context(), targetID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	job, err := s.Extraction.RequestRun(r.Context(), user.ID, target.SiteID, targetID, user.ID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// ---------------------------------------------------------------------------
// records
// ---------------------------------------------------------------------------

func (s *Server) handleListExtractRecords(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	q := r.URL.Query()
	f := extract.RecordFilter{
		OwnerID:  user.ID,
		SiteID:   q.Get("site"),
		Query:    strings.TrimSpace(q.Get("q")),
		Category: q.Get("category"),
		Status:   q.Get("status"),
		Sort:     q.Get("sort"),
		Page:     queryInt(r, "page", 1),
		PageSize: queryInt(r, "page_size", 25),
	}
	recs, total, err := s.Extraction.Store.ListRecords(r.Context(), f)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	cols, err := s.Extraction.Store.FieldNames(r.Context(), user.ID, f.SiteID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if recs == nil {
		recs = []extract.Record{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"records": recs, "total": total, "page": f.Page, "page_size": f.PageSize,
		"columns": cols,
	})
}

func (s *Server) handleGetExtractRecord(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	rec, err := s.Extraction.Store.GetRecord(r.Context(), user.ID, chi.URLParam(r, "rid"))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	changes, _ := s.Extraction.Store.Changes(r.Context(), rec.ID)
	writeJSON(w, http.StatusOK, map[string]any{"record": rec, "changes": changes})
}

func (s *Server) handleRecordChanges(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	rec, err := s.Extraction.Store.GetRecord(r.Context(), user.ID, chi.URLParam(r, "rid"))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	changes, err := s.Extraction.Store.Changes(r.Context(), rec.ID)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changes": changes})
}

func (s *Server) handleFieldNames(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	cols, err := s.Extraction.Store.FieldNames(r.Context(), user.ID, r.URL.Query().Get("site"))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"columns": cols})
}

// ---------------------------------------------------------------------------
// jobs
// ---------------------------------------------------------------------------

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	jobs, err := s.Extraction.Store.ListJobs(r.Context(), user.ID, r.URL.Query().Get("site"),
		queryInt(r, "limit", 50))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if jobs == nil {
		jobs = []extract.Job{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (s *Server) handleJobLogs(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	logs, err := s.Extraction.Store.JobLogs(r.Context(), user.ID, chi.URLParam(r, "jid"))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if logs == nil {
		logs = []extract.JobLog{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	if err := s.Extraction.Store.CancelJob(r.Context(), user.ID, chi.URLParam(r, "jid")); err != nil {
		s.writeExtractError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// exports
// ---------------------------------------------------------------------------

func (s *Server) handleCreateExport(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var in extract.ExportRequest
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "reason": err.Error()})
		return
	}
	e, err := s.Extraction.Export(r.Context(), user.ID, in)
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

func (s *Server) handleListExports(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	list, err := s.Extraction.Store.ListExports(r.Context(), user.ID, r.URL.Query().Get("site"),
		queryInt(r, "limit", 25))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if list == nil {
		list = []extract.Export{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"exports": list})
}

// handleDownloadExport streams a generated file. Ownership is checked in the
// store; the storage key never leaves the server, so an export cannot be fetched
// by guessing a path.
func (s *Server) handleDownloadExport(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	e, err := s.Extraction.Store.GetExport(r.Context(), user.ID, chi.URLParam(r, "eid"))
	if err != nil {
		s.writeExtractError(w, err)
		return
	}
	if s.Store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "storage_unavailable"})
		return
	}
	rc, err := s.Store.Open(e.StorageKey)
	if err != nil {
		s.Log.Error("export file missing", "export", e.ID, "key", e.StorageKey, "err", err)
		writeJSON(w, http.StatusGone, map[string]string{"error": "export_file_expired"})
		return
	}
	defer rc.Close()

	// Name the file after what it contains: "tenderradar-books-toscrape-com-
	// 20261219-2050.pdf" beats "tenderradar-export-…" in a downloads folder.
	stem := "all-sites"
	if e.Domain != "" {
		stem = sanitiseFilename(e.Domain)
	}
	filename := fmt.Sprintf("tenderradar-%s-%s.%s", stem,
		e.CreatedAt.Format("20060102-1504"), extract.ExportExtension(e.Format))
	w.Header().Set("Content-Type", contentTypeForExport(e.Format))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.Copy(w, rc); err != nil {
		s.Log.Warn("export download interrupted", "export", e.ID, "err", err)
	}
}

func contentTypeForExport(format string) string {
	switch format {
	case "pdf":
		return "application/pdf"
	case "csv":
		return "text/csv; charset=utf-8"
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	}
	return "application/octet-stream"
}

// sanitiseFilename turns a host into something safe in a Content-Disposition
// header on every platform.
func sanitiseFilename(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.' || r == '-' || r == '_':
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "export"
	}
	return out
}
