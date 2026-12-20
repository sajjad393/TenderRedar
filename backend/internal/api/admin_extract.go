package api

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/tenderradar/backend/internal/auth"
)

// Operator routes for the universal extraction engine: the scraper overview,
// the classification queue and the promotion path that turns an extracted
// record into a directory tender.
//
// They are mounted inside MountAdmin so the same RequireAuth + RequireRole
// middleware, the same audit helper and the same error mapping apply. There is
// no second admin surface.
func mountAdminExtract(s *Server, r chi.Router) {
	r.Get("/extraction/overview", s.handleAdminExtractionOverview)
	r.Get("/extraction/classifications", s.handleAdminListClassifications)
	r.Post("/extraction/records/{id}/classify", s.handleAdminClassifyRecord)
	r.Post("/extraction/records/{id}/promote", s.handleAdminPromoteRecord)
}

func (s *Server) handleAdminExtractionOverview(w http.ResponseWriter, r *http.Request) {
	o, err := s.Admin.ExtractionOverview(r.Context())
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) handleAdminListClassifications(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := s.Admin.ListPendingClassifications(r.Context(), limit)
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": rows, "count": len(rows)})
}

func (s *Server) handleAdminClassifyRecord(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Category string `json:"category"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	if err := s.Admin.ClassifyRecord(r.Context(), chi.URLParam(r, "id"), body.Category, adminActor(r)); err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "classified"})
}

// handleAdminPromoteRecord is the operator decision that turns one extracted
// record into a published tender: it is the only path from a subscriber's
// website into the directory.
func (s *Server) handleAdminPromoteRecord(w http.ResponseWriter, r *http.Request) {
	actor := adminActor(r)
	if actor.ActorID == "" {
		if u, ok := auth.UserFrom(r.Context()); ok {
			actor.ActorID = u.ID
		}
	}
	res, err := s.Admin.PromoteRecord(r.Context(), chi.URLParam(r, "id"), actor)
	if err != nil {
		s.writeAdminError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
