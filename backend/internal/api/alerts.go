package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/notify"
)

// MountAlerts registers the subscriber endpoints: saved tenders, alert
// preferences, and the two endpoints that must work without a session at all
// (unsubscribe and the provider's bounce webhook).
func (s *Server) MountAlerts(r chi.Router) {
	if s.Alerts == nil {
		return
	}

	// Public: the unsubscribe link in a ten-month-old email, opened in a browser
	// that has never signed in.
	r.Post("/unsubscribe", s.handleUnsubscribe)
	r.Get("/unsubscribe/{token}", s.handleUnsubscribeInfo)

	// Public, but authenticated by a shared secret rather than a session: this
	// is the mail provider calling us, not a user.
	r.Post("/email/events", s.handleEmailEvent)

	r.Group(func(r chi.Router) {
		r.Use(s.requireUser)
		r.Get("/me/saved", s.handleListSaved)
		r.Put("/me/saved/{code}", s.handleSaveTender)
		r.Delete("/me/saved/{code}", s.handleUnsaveTender)
		r.Get("/me/preferences", s.handleGetPreferences)
		r.Put("/me/preferences", s.handlePutPreferences)
		r.Post("/me/preferences/test", s.handleSendTestDigest)
	})
}

// requireUser adapts the auth middleware but also rejects inactive accounts,
// because a deactivated user's refresh token is still technically valid.
func (s *Server) requireUser(next http.Handler) http.Handler {
	if s.Auth == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.writeError(w, http.StatusServiceUnavailable, "auth_unavailable", "Sign-in is not configured")
		})
	}
	return s.Auth.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := auth.UserFrom(r.Context())
		if !ok || !u.IsActive {
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "Sign in to continue")
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// ---------------------------------------------------------------------------
// saved tenders
// ---------------------------------------------------------------------------

func (s *Server) handleListSaved(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFrom(r.Context())
	items, err := s.Alerts.ListSaved(r.Context(), u.ID)
	if err != nil {
		s.Log.Error("list saved tenders", "err", err)
		s.unavailable(w, "saved_tenders_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items)})
}

func (s *Server) handleSaveTender(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFrom(r.Context())
	code := strings.TrimSpace(chi.URLParam(r, "code"))

	var note *string
	if r.ContentLength > 0 {
		var body struct {
			Note string `json:"note"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err == nil && body.Note != "" {
			note = &body.Note
		}
	}

	saved, err := s.Alerts.SaveTender(r.Context(), u.ID, code, note)
	if errors.Is(err, notify.ErrTenderNotFound) {
		s.writeError(w, http.StatusNotFound, "tender_not_found", "No tender with that code")
		return
	}
	if err != nil {
		s.Log.Error("save tender", "err", err, "code", code)
		s.unavailable(w, "saved_tenders_unavailable")
		return
	}
	status := http.StatusOK
	if saved {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"saved": true, "created": saved})
}

func (s *Server) handleUnsaveTender(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFrom(r.Context())
	code := strings.TrimSpace(chi.URLParam(r, "code"))
	removed, err := s.Alerts.UnsaveTender(r.Context(), u.ID, code)
	if err != nil {
		s.Log.Error("unsave tender", "err", err, "code", code)
		s.unavailable(w, "saved_tenders_unavailable")
		return
	}
	if !removed {
		s.writeError(w, http.StatusNotFound, "not_saved", "That tender is not in your saved list")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// preferences
// ---------------------------------------------------------------------------

type preferencesBody struct {
	Keywords    []string `json:"keywords"`
	CategoryIDs []string `json:"category_ids"`
	OrgIDs      []string `json:"org_ids"`
	HQCities    []string `json:"hq_cities"`
	Cadence     string   `json:"digest_cadence"`
	IsEnabled   *bool    `json:"is_enabled"`
	QuietHours  *bool    `json:"quiet_hours"`
}

func (s *Server) handleGetPreferences(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFrom(r.Context())
	pref, err := s.Alerts.Preferences(r.Context(), u.ID)
	if err != nil {
		s.Log.Error("load preferences", "err", err)
		s.unavailable(w, "preferences_unavailable")
		return
	}
	unsub := ""
	if s.Alerts.Token != nil && pref.ID != "" {
		if tok, err := s.Alerts.Token.Sign(pref.ID); err == nil {
			unsub = tok
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"preference":        pref,
		"unsubscribe_token": unsub,
	})
}

func (s *Server) handlePutPreferences(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFrom(r.Context())

	var body preferencesBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&body); err != nil {
		s.badRequest(w, "body", "Expected a JSON object")
		return
	}
	cadence := notify.Cadence(strings.TrimSpace(body.Cadence))
	if cadence == "" {
		cadence = notify.Daily
	}
	if !cadence.Valid() {
		s.badRequest(w, "digest_cadence", "Must be instant, daily or weekly")
		return
	}
	for _, c := range body.HQCities {
		switch c {
		case "Islamabad", "Rawalpindi", "Other":
		default:
			s.badRequest(w, "hq_cities", "Unknown city "+c)
			return
		}
	}
	if len(body.Keywords) > 20 {
		s.badRequest(w, "keywords", "At most 20 keywords")
		return
	}

	pref, err := s.Alerts.SavePreferences(r.Context(), u.ID, notify.Preference{
		Keywords:    cleanStrings(body.Keywords),
		CategoryIDs: cleanStrings(body.CategoryIDs),
		OrgIDs:      cleanStrings(body.OrgIDs),
		Cities:      cleanStrings(body.HQCities),
		Cadence:     cadence,
		IsEnabled:   body.IsEnabled == nil || *body.IsEnabled,
		QuietHours:  body.QuietHours == nil || *body.QuietHours,
	})
	if errors.Is(err, notify.ErrBadReference) {
		s.badRequest(w, "criteria", "One of the categories or organisations does not exist")
		return
	}
	if err != nil {
		s.Log.Error("save preferences", "err", err)
		s.unavailable(w, "preferences_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preference": pref})
}

// handleSendTestDigest mails the caller their digest right now, using the same
// renderer and sender as the real thing.
//
// This exists because "did my alerts work?" is otherwise unanswerable until the
// next morning, and the first thing a subscriber does after setting criteria is
// wonder whether they saved them.
func (s *Server) handleSendTestDigest(w http.ResponseWriter, r *http.Request) {
	u, _ := auth.UserFrom(r.Context())
	n, err := s.Alerts.SendTest(r.Context(), u.ID)
	if errors.Is(err, notify.ErrNoCriteria) {
		s.writeError(w, http.StatusBadRequest, "no_criteria", "Add a keyword, category, organisation or city first")
		return
	}
	if errors.Is(err, notify.ErrSuppressed) {
		s.writeError(w, http.StatusForbidden, "suppressed", "This address is on the suppression list")
		return
	}
	if err != nil {
		s.Log.Error("send test digest", "err", err)
		s.unavailable(w, "mail_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "matches": n})
}

// ---------------------------------------------------------------------------
// unsubscribe (no session)
// ---------------------------------------------------------------------------

func (s *Server) handleUnsubscribeInfo(w http.ResponseWriter, r *http.Request) {
	token := chi.URLParam(r, "token")
	pref, err := s.Alerts.PreferenceByToken(r.Context(), token)
	if errors.Is(err, notify.ErrBadToken) {
		s.writeError(w, http.StatusNotFound, "invalid_token", "That unsubscribe link is not valid")
		return
	}
	if err != nil {
		s.unavailable(w, "preferences_unavailable")
		return
	}
	// Deliberately minimal: an unsubscribe link must not become a way to read
	// someone's alert settings by guessing tokens.
	writeJSON(w, http.StatusOK, map[string]any{
		"valid":            true,
		"cadence":          pref.Cadence,
		"already_disabled": !pref.IsEnabled,
	})
}

func (s *Server) handleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		s.badRequest(w, "body", "Expected {\"token\": \"...\"}")
		return
	}
	pref, err := s.Alerts.Unsubscribe(r.Context(), body.Token)
	if errors.Is(err, notify.ErrBadToken) {
		s.writeError(w, http.StatusNotFound, "invalid_token", "That unsubscribe link is not valid")
		return
	}
	if err != nil {
		s.Log.Error("unsubscribe", "err", err)
		s.unavailable(w, "preferences_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"unsubscribed": true,
		"cadence":      pref.Cadence,
	})
}

// ---------------------------------------------------------------------------
// provider webhook (bounces / complaints — spec §9.5)
// ---------------------------------------------------------------------------

func (s *Server) handleEmailEvent(w http.ResponseWriter, r *http.Request) {
	// Shared-secret auth. A provider webhook has no session, so the secret is
	// the only thing standing between an attacker and "suppress any address you
	// like", which is a denial of service on a competitor's alerts.
	secret := []byte(s.Cfg.InternalAPIToken)
	got := []byte(r.Header.Get("X-Webhook-Token"))
	if len(secret) == 0 || subtle.ConstantTimeCompare(got, secret) != 1 {
		s.writeError(w, http.StatusUnauthorized, "unauthorized", "Invalid webhook token")
		return
	}

	var body struct {
		Email      string         `json:"email"`
		Event      string         `json:"event"`
		ProviderID string         `json:"provider_id"`
		Detail     map[string]any `json:"detail"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		s.badRequest(w, "body", "Expected a JSON event")
		return
	}
	if body.Email == "" {
		s.badRequest(w, "email", "Required")
		return
	}
	switch body.Event {
	case "bounce", "complaint", "delivered", "opened":
	default:
		s.badRequest(w, "event", "Must be bounce, complaint, delivered or opened")
		return
	}

	action, err := s.Alerts.RecordEmailEvent(r.Context(), body.Email, body.Event, body.ProviderID, body.Detail)
	if err != nil {
		s.Log.Error("record email event", "err", err, "event", body.Event)
		s.unavailable(w, "email_events_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recorded": true, "action": action})
}

func cleanStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[strings.ToLower(s)] {
			continue
		}
		seen[strings.ToLower(s)] = true
		out = append(out, s)
	}
	return out
}
