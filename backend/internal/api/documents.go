package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
)

// documentRow is the minimum a download decision needs.
type documentRow struct {
	ID             string
	TenderID       string
	TenderPublicID string
	OriginalURL    string
	StorageKey     *string
	Title          *string
	MimeType       *string
	FileSize       *int64
	ScanStatus     string
	CopyAllowed    bool
	IsPublished    bool
}

// documentStore is the read side the endpoint needs. Defined here so tests can
// substitute a stub without a database.
type documentStore interface {
	DocumentForDownload(ctx context.Context, id string) (documentRow, error)
}

var errDocumentNotFound = errors.New("api: document not found")

// MountDocuments registers the download surface (spec §5.4).
//
// The rule this endpoint enforces: a file is served only when (a) the source's
// terms allow us to host a copy, (b) the copy exists, and (c) a scanner said it
// was clean. Anything else gets the original URL instead — we link, we do not
// proxy.
func (s *Server) MountDocuments(r chi.Router) {
	r.Get("/documents/{id}/url", s.handleDocumentURL)
}

// MountFiles serves signed document URLs at the root, not under /api/v1: the
// signature in the query string is the credential, and keeping the path stable
// means a link handed out today still works after the API is versioned again.
func (s *Server) MountFiles(r chi.Router) {
	if s.Store == nil {
		return
	}
	fileServer, ok := s.Store.(http.Handler)
	if !ok {
		return
	}
	r.Method(http.MethodGet, "/files/*", fileServer)
	r.Method(http.MethodHead, "/files/*", fileServer)
}

type documentLink struct {
	ID          string `json:"id"`
	Title       string `json:"title,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	SizeBytes   *int64 `json:"size_bytes,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
	OriginalURL string `json:"original_url"`
	Hosted      bool   `json:"hosted"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	// Reason explains, without leaking internals, why a copy is not offered.
	Reason string `json:"reason,omitempty"`
}

func (s *Server) handleDocumentURL(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" || len(id) > 64 {
		s.badRequest(w, "id", "must be a document id")
		return
	}

	if s.Documents == nil || s.Store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "unavailable", "reason": "document storage not configured",
		})
		return
	}

	row, err := s.Documents.DocumentForDownload(r.Context(), id)
	if err != nil {
		if errors.Is(err, errDocumentNotFound) || errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		s.Log.Error("document lookup failed", "id", id, "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "unavailable", "reason": "document store unreachable",
		})
		return
	}

	link := documentLink{
		ID:          row.ID,
		OriginalURL: row.OriginalURL,
		Hosted:      false,
	}
	if row.Title != nil {
		link.Title = *row.Title
	}
	if row.MimeType != nil {
		link.MimeType = *row.MimeType
	}
	if row.FileSize != nil {
		link.SizeBytes = row.FileSize
	}

	switch {
	case !row.CopyAllowed:
		link.Reason = "source terms allow linking only"
	case row.StorageKey == nil:
		link.Reason = "no local copy stored"
	case row.ScanStatus == "infected":
		link.Reason = "file failed the malware scan"
	case row.ScanStatus != "clean" && !(s.Cfg.AllowUnscannedDocuments && row.ScanStatus == "skipped"):
		// pending / skipped-in-production: we will not serve bytes no scanner
		// has vouched for.
		link.Reason = "file has not been verified clean"
	default:
		ttl := s.Cfg.StorageSignTTL
		if ttl <= 0 {
			ttl = 10 * time.Minute
		}
		// A caller may ask for a shorter link but never a longer one.
		if v := r.URL.Query().Get("ttl"); v != "" {
			if secs, convErr := strconv.Atoi(v); convErr == nil && secs > 0 {
				if requested := time.Duration(secs) * time.Second; requested < ttl {
					ttl = requested
				}
			} else if convErr != nil {
				s.badRequest(w, "ttl", "must be a positive number of seconds")
				return
			}
		}
		signed, signErr := s.Store.SignPath(*row.StorageKey, ttl, time.Now())
		if signErr != nil {
			s.Log.Error("could not sign document path", "id", id, "err", signErr)
			link.Reason = "copy unavailable"
			break
		}
		if !s.Store.Exists(*row.StorageKey) {
			// The row outlived the file (retention sweep, disk loss): be honest
			// rather than hand out a URL that 404s.
			s.Log.Warn("document row has no file on disk", "id", id, "key", *row.StorageKey)
			link.Reason = "copy unavailable"
			break
		}
		link.Hosted = true
		link.DownloadURL = signed
		link.ExpiresAt = time.Now().Add(ttl).UTC().Format(time.RFC3339)
	}

	// A missing copy is not an error: the client still gets the source link.
	w.Header().Set("Cache-Control", "private, max-age=30")
	writeJSON(w, http.StatusOK, link)
}

// postgresDocumentStore implements documentStore over the read model.
type postgresDocumentStore struct {
	pool interface {
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	}
}

func (p postgresDocumentStore) DocumentForDownload(ctx context.Context, id string) (documentRow, error) {
	var row documentRow
	err := p.pool.QueryRow(ctx, `
		SELECT d.id::text, d.tender_id::text, t.public_code, d.original_url,
		       d.storage_key, d.title, d.mime_type, d.file_size_bytes,
		       d.scan_status, s.allow_document_copy, t.is_published
		FROM tender_documents d
		JOIN tenders t ON t.id = d.tender_id
		JOIN tender_sources s ON s.id = d.source_id
		WHERE d.id = $1 AND d.is_latest`, id).Scan(
		&row.ID, &row.TenderID, &row.TenderPublicID, &row.OriginalURL,
		&row.StorageKey, &row.Title, &row.MimeType, &row.FileSize,
		&row.ScanStatus, &row.CopyAllowed, &row.IsPublished)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, errDocumentNotFound
	}
	return row, err
}

// Documents exposes the read model to the router.
func NewDocumentStore(pool interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
},
) documentStore {
	return postgresDocumentStore{pool: pool}
}
