package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tenderradar/backend/internal/catalog"
	"github.com/tenderradar/backend/internal/obs"
)

// MountCatalog registers the public read surface (spec §7).
func (s *Server) MountCatalog(r chi.Router) {
	r.Get("/tenders", s.handleListTenders)
	r.Get("/tenders/{codeOrSlug}", s.handleGetTender)
	r.Get("/organizations", s.handleListOrganizations)
	r.Get("/organizations/{slug}", s.handleGetOrganization)
	r.Get("/categories", s.handleListCategories)
	r.Get("/sources", s.handleListSources)
	r.Get("/stats", s.handleStats)
}

var (
	validCities   = set("Islamabad", "Rawalpindi")
	validNotice   = set("tender", "ifb", "rfp", "prequalification", "eoi", "corrigendum", "extension", "cancellation", "retender", "announcement")
	validStatus   = set("upcoming", "open", "closing_soon", "closed", "cancelled", "awarded", "retendered", "unknown")
	validSort     = set("newest", "closing_soon", "relevance")
	validOrgTypes = set("federal", "provincial", "district", "municipal", "cantonment", "university", "hospital", "authority", "corporation", "other")
)

func set(vals ...string) map[string]bool {
	m := make(map[string]bool, len(vals))
	for _, v := range vals {
		m[v] = true
	}
	return m
}

// badRequest writes the one error shape the frontend handles.
func (s *Server) badRequest(w http.ResponseWriter, field, reason string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{
		"error":  "invalid_parameter",
		"field":  field,
		"reason": reason,
	})
}

func (s *Server) handleListTenders(w http.ResponseWriter, r *http.Request) {
	// Validate the request before touching the backend: a malformed filter is
	// the caller's bug whether or not the read model is available.
	q := r.URL.Query()

	f := catalog.Filter{
		Q:                strings.TrimSpace(q.Get("q")),
		OrganizationID:   q.Get("org_id"),
		OrganizationSlug: q.Get("org_slug"),
		HQCity:           q.Get("hq_city"),
		ProjectLocation:  q.Get("project_location"),
		CategorySlug:     q.Get("category"),
		NoticeType:       q.Get("type"),
		Status:           q.Get("status"),
		SourceCode:       q.Get("source"),
		Sort:             q.Get("sort"),
	}

	if f.HQCity != "" && !validCities[f.HQCity] {
		s.badRequest(w, "hq_city", "must be Islamabad or Rawalpindi")
		return
	}
	if f.NoticeType != "" && !validNotice[f.NoticeType] {
		s.badRequest(w, "type", "unknown notice type")
		return
	}
	if f.Status != "" && !validStatus[f.Status] {
		s.badRequest(w, "status", "unknown status")
		return
	}
	if f.Sort != "" && !validSort[f.Sort] {
		s.badRequest(w, "sort", "must be newest or closing_soon")
		return
	}

	var err error
	if f.PublishedFrom, err = parseDateParam(q.Get("pub_from")); err != nil {
		s.badRequest(w, "pub_from", err.Error())
		return
	}
	if f.PublishedTo, err = parseDateParam(q.Get("pub_to")); err != nil {
		s.badRequest(w, "pub_to", err.Error())
		return
	}
	if f.ClosingFrom, err = parseDateParam(q.Get("close_from")); err != nil {
		s.badRequest(w, "close_from", err.Error())
		return
	}
	if f.ClosingTo, err = parseDateParam(q.Get("close_to")); err != nil {
		s.badRequest(w, "close_to", err.Error())
		return
	}

	if v := q.Get("page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			s.badRequest(w, "page", "must be a positive integer")
			return
		}
		f.Page = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 50 {
			s.badRequest(w, "limit", "must be between 1 and 50")
			return
		}
		f.Limit = n
	}
	if v := q.Get("cursor"); v != "" {
		cur, err := decodeCursor(v)
		if err != nil {
			s.badRequest(w, "cursor", "malformed cursor")
			return
		}
		f.Cursor = cur
	}

	if s.Catalog == nil {
		s.unavailable(w, "catalog not configured")
		return
	}

	page, err := s.Catalog.ListTenders(r.Context(), f)
	if err != nil {
		s.Log.Error("list tenders failed", "err", err, "request_id", obs.RequestIDFrom(r.Context()))
		s.unavailable(w, "search failed")
		return
	}
	page.Items = nonNil(page.Items)
	publicCache(w, r, 60, &page)
}

func (s *Server) handleGetTender(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		s.unavailable(w, "catalog not configured")
		return
	}
	key := chi.URLParam(r, "codeOrSlug")
	detail, err := s.Catalog.GetTender(r.Context(), key)
	var merged catalog.ErrMerged
	if errors.As(err, &merged) {
		// Permanent redirect: keep the citation working and let crawlers move on.
		w.Header().Set("Location", "/api/v1/tenders/"+merged.SurvivorCode)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.WriteHeader(http.StatusMovedPermanently)
		return
	}
	if errors.Is(err, catalog.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "path": r.URL.Path})
		return
	}
	if err != nil {
		s.Log.Error("get tender failed", "err", err, "key", key, "request_id", obs.RequestIDFrom(r.Context()))
		s.unavailable(w, "lookup failed")
		return
	}
	publicCache(w, r, 300, detail)
}

func (s *Server) handleListOrganizations(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		s.unavailable(w, "catalog not configured")
		return
	}
	q := r.URL.Query()
	city := q.Get("hq_city")
	if city != "" && !validCities[city] {
		s.badRequest(w, "hq_city", "must be Islamabad or Rawalpindi")
		return
	}
	orgType := q.Get("type")
	if orgType != "" && !validOrgTypes[orgType] {
		s.badRequest(w, "type", "unknown organisation type")
		return
	}
	page := 1
	limit := 50
	if v := q.Get("page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			s.badRequest(w, "page", "must be a positive integer")
			return
		}
		page = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			s.badRequest(w, "limit", "must be between 1 and 100")
			return
		}
		limit = n
	}

	rows, total, err := s.Catalog.ListOrganizations(r.Context(), city, orgType, strings.TrimSpace(q.Get("q")), page, limit)
	if err != nil {
		s.Log.Error("list organizations failed", "err", err, "request_id", obs.RequestIDFrom(r.Context()))
		s.unavailable(w, "lookup failed")
		return
	}
	publicCache(w, r, 300, map[string]any{
		"items": nonNil(rows), "total": total, "page": page, "limit": limit,
		"has_more": page*limit < total,
	})
}

func (s *Server) handleGetOrganization(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		s.unavailable(w, "catalog not configured")
		return
	}
	org, err := s.Catalog.GetOrganization(r.Context(), chi.URLParam(r, "slug"))
	if errors.Is(err, catalog.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "path": r.URL.Path})
		return
	}
	if err != nil {
		s.Log.Error("get organization failed", "err", err, "request_id", obs.RequestIDFrom(r.Context()))
		s.unavailable(w, "lookup failed")
		return
	}
	publicCache(w, r, 300, org)
}

func (s *Server) handleListCategories(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		s.unavailable(w, "catalog not configured")
		return
	}
	rows, err := s.Catalog.ListCategories(r.Context())
	if err != nil {
		s.Log.Error("list categories failed", "err", err, "request_id", obs.RequestIDFrom(r.Context()))
		s.unavailable(w, "lookup failed")
		return
	}
	publicCache(w, r, 600, map[string]any{"items": nonNil(rows)})
}

func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		s.unavailable(w, "catalog not configured")
		return
	}
	rows, err := s.Catalog.ListSources(r.Context())
	if err != nil {
		s.Log.Error("list sources failed", "err", err, "request_id", obs.RequestIDFrom(r.Context()))
		s.unavailable(w, "lookup failed")
		return
	}
	publicCache(w, r, 300, map[string]any{"items": nonNil(rows)})
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		s.unavailable(w, "catalog not configured")
		return
	}
	stats, err := s.Catalog.Stats(r.Context(), time.Now())
	if err != nil {
		s.Log.Error("stats failed", "err", err, "request_id", obs.RequestIDFrom(r.Context()))
		s.unavailable(w, "lookup failed")
		return
	}
	publicCache(w, r, 60, stats)
}

func (s *Server) unavailable(w http.ResponseWriter, reason string) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "unavailable", "reason": reason,
	})
}

// publicCache marks a response cacheable by the CDN and the browser, and gives
// it an ETag so a client that already holds this representation can revalidate
// for 304 and no body (spec §6.4).
//
// The tag is derived from the response bytes, not from a row timestamp: it can
// only be wrong if the bytes differ, so a field the API merely re-renders does
// not force a refetch and a field it gains cannot be missed.
func publicCache(w http.ResponseWriter, r *http.Request, seconds int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		// Encoding our own struct failing is a bug, not a client error.
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal_error"}`))
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`

	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "public, max-age="+strconv.Itoa(seconds)+
		", s-maxage="+strconv.Itoa(seconds*5)+", stale-while-revalidate=30")

	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		// 304 carries the validators, never a body.
		h.Del("Content-Type")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(body, '\n'))
}

// etagMatches implements RFC 9110 §13.1.2 weakly: W/"x" and "x" are the same
// representation here because the tag is a hash of the bytes we compare.
func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" {
		return false
	}
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}
	want := strings.TrimPrefix(etag, "W/")
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if strings.TrimPrefix(candidate, "W/") == want {
			return true
		}
	}
	return false
}

// nonNil turns a nil slice into an empty one so JSON renders [] not null.
func nonNil[T any](in []T) []T {
	if in == nil {
		return []T{}
	}
	return in
}

// parseDateParam accepts RFC3339 or a plain YYYY-MM-DD (interpreted in PKT,
// because that is what a user means by "closing after 20 Dec").
func parseDateParam(v string) (*time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		utc := t.UTC()
		return &utc, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", v, pkt); err == nil {
		utc := t.UTC()
		return &utc, nil
	}
	return nil, errors.New("must be YYYY-MM-DD or RFC3339")
}

var pkt = time.FixedZone("PKT", 5*60*60)

func encodeCursor(c catalog.Cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(v string) (*catalog.Cursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return nil, err
	}
	var c catalog.Cursor
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.ID == "" || c.ClosingDate.IsZero() {
		return nil, errors.New("incomplete cursor")
	}
	return &c, nil
}
