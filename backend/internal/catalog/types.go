// Package catalog is the public read model: the only code path the website
// uses to read tenders. It deliberately speaks in filter/sort/page terms so the
// HTTP layer stays a thin translation and the SQL stays in one place.
package catalog

import "time"

// Sort modes supported by the public list endpoint (spec §7).
const (
	SortNewest      = "newest"
	SortClosingSoon = "closing_soon"
	// SortRelevance ranks by how well a tender matched the text query. With no
	// query it degrades to newest; with one it is also what "newest" means,
	// because a search box that ignores relevance is just a filter.
	SortRelevance = "relevance"
)

// Filter is one public search. Zero values mean "no constraint".
type Filter struct {
	Q                string
	OrganizationID   string
	OrganizationSlug string
	HQCity           string
	ProjectLocation  string
	CategorySlug     string
	NoticeType       string
	Status           string
	SourceCode       string

	PublishedFrom *time.Time
	PublishedTo   *time.Time
	ClosingFrom   *time.Time
	ClosingTo     *time.Time

	Sort  string
	Page  int
	Limit int

	// Relaxed asks for typo tolerance instead of strict matching. It is set by
	// ListTenders itself on a second pass, never by a caller: loosening a
	// search is a decision the search code makes after a strict search found
	// nothing, not something a client should have to know about.
	Relaxed bool

	// Cursor is a keyset position, used for closing_soon ordering where an
	// offset would drift as deadlines pass between page loads.
	Cursor *Cursor
}

// Cursor is the (closing_date, id) keyset position.
type Cursor struct {
	ClosingDate time.Time `json:"closing_date"`
	ID          string    `json:"id"`
}

// TenderCard is the list projection: exactly what a card renders, nothing more.
type TenderCard struct {
	ID               string       `json:"id"`
	PublicCode       string       `json:"public_code"`
	Slug             string       `json:"slug"`
	Title            string       `json:"title"`
	ReferenceNumber  *string      `json:"reference_number,omitempty"`
	Organization     OrgRef       `json:"organization"`
	IssuingOffice    *string      `json:"issuing_office,omitempty"`
	NoticeType       string       `json:"notice_type"`
	ProcurementType  string       `json:"procurement_type"`
	Category         *CategoryRef `json:"category,omitempty"`
	ProjectLocation  *string      `json:"project_location,omitempty"`
	PublicationDate  *time.Time   `json:"publication_date,omitempty"`
	ClosingDate      *time.Time   `json:"closing_date,omitempty"`
	BidOpeningDate   *time.Time   `json:"bid_opening_date,omitempty"`
	ClosingPrecision string       `json:"closing_precision"`
	Status           string       `json:"status"`
	StatusSource     string       `json:"status_source"`
	EstimatedValue   *string      `json:"estimated_value,omitempty"`
	Currency         *string      `json:"currency,omitempty"`
	SourceURL        string       `json:"original_source_url"`
	LastVerifiedAt   time.Time    `json:"last_verified_at"`
}

// OrgRef is the minimal issuer identity every card shows.
type OrgRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
	// HQCity is the badge that proves V1 scope; it is never derived from the
	// project location (spec §3).
	HQCity string `json:"hq_city"`
}

type CategoryRef struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// Facets are the counts the sidebar renders.
type Facets struct {
	Total      int            `json:"total"`
	ByStatus   map[string]int `json:"by_status"`
	ByCity     map[string]int `json:"by_city"`
	ByCategory map[string]int `json:"by_category"`
	ByNotice   map[string]int `json:"by_notice_type"`
}

// Page is one result page plus its facets.
type Page struct {
	Items      []TenderCard `json:"items"`
	Facets     Facets       `json:"facets"`
	Page       int          `json:"page"`
	Limit      int          `json:"limit"`
	HasMore    bool         `json:"has_more"`
	NextCursor *Cursor      `json:"next_cursor,omitempty"`
	// Relaxed reports that no notice matched the query exactly, and these are
	// the near misses. The page says so rather than pretending it matched.
	Relaxed bool `json:"relaxed,omitempty"`
}

// SourceRecord is one portal's version of the tender.
type SourceRecord struct {
	SourceCode  string    `json:"source_code"`
	SourceName  string    `json:"source_name"`
	ExternalID  string    `json:"external_id"`
	URL         string    `json:"url"`
	Reference   *string   `json:"reference,omitempty"`
	Confidence  float64   `json:"match_confidence"`
	MatchReason *string   `json:"match_reason,omitempty"`
	LastSeenAt  time.Time `json:"last_seen_at"`
}

type Document struct {
	ID          string  `json:"id"`
	DocType     string  `json:"doc_type"`
	Title       *string `json:"title,omitempty"`
	URL         string  `json:"original_url"`
	MimeType    *string `json:"mime_type,omitempty"`
	FileSize    *int64  `json:"file_size_bytes,omitempty"`
	ScanStatus  string  `json:"scan_status"`
	OCRStatus   string  `json:"ocr_status"`
	FetchStatus string  `json:"fetch_status"`
	// StorageKey is omitted from public responses unless the operator allowed
	// copying (allow_document_copy) — linking is always allowed, hosting is not.
	StorageKey *string `json:"-"`
	HasCopy    bool    `json:"has_local_copy"`
	Version    int     `json:"version_no"`
}

type Change struct {
	FieldName  string    `json:"field_name"`
	OldValue   *string   `json:"old_value,omitempty"`
	NewValue   *string   `json:"new_value,omitempty"`
	DetectedAt time.Time `json:"detected_at"`
	SourceURL  *string   `json:"source_url,omitempty"`
}

type ParentRef struct {
	ID         string `json:"id"`
	PublicCode string `json:"public_code"`
	Slug       string `json:"slug"`
	Title      string `json:"title"`
	NoticeType string `json:"notice_type"`
}

// TenderDetail is the full canonical record (spec §7 detail contract).
type TenderDetail struct {
	TenderCard
	Description       *string        `json:"description,omitempty"`
	BidOpeningDate    *time.Time     `json:"bid_opening_date,omitempty"`
	BidSecurityText   *string        `json:"bid_security_text,omitempty"`
	TenderNature      *string        `json:"tender_nature,omitempty"`
	ProcurementMethod *string        `json:"procurement_method,omitempty"`
	ClosingTimezone   string         `json:"closing_timezone"`
	Version           int            `json:"current_version"`
	Sources           []SourceRecord `json:"sources"`
	Documents         []Document     `json:"documents"`
	Changes           []Change       `json:"changes"`
	Parent            *ParentRef     `json:"parent_tender"`
}

// OrganizationRow is one row of the public organisation directory.
type OrganizationRow struct {
	ID             string  `json:"id"`
	Slug           string  `json:"slug"`
	Name           string  `json:"name"`
	Type           string  `json:"type"`
	HQCity         string  `json:"hq_city"`
	Website        *string `json:"official_website,omitempty"`
	ProcurementURL *string `json:"procurement_url,omitempty"`
	ActiveTenders  int     `json:"active_tenders"`
}

type OrganizationDetail struct {
	OrganizationRow
	Address *string  `json:"headquarters_address,omitempty"`
	Aliases []string `json:"aliases"`
}

type CategoryRow struct {
	// ID is exposed because the alert preferences store category ids: the
	// account page has to send back something the API can validate, and a slug
	// would mean two identifiers for one row.
	ID            string  `json:"id"`
	Slug          string  `json:"slug"`
	Name          string  `json:"name"`
	Description   *string `json:"description,omitempty"`
	ActiveTenders int     `json:"active_tenders"`
}

// SourceRow is the public transparency list (spec §7).
type SourceRow struct {
	Code              string     `json:"code"`
	Name              string     `json:"name"`
	BaseURL           *string    `json:"base_url,omitempty"`
	Jurisdiction      *string    `json:"jurisdiction,omitempty"`
	LegalReviewStatus string     `json:"legal_review_status"`
	LastSuccessAt     *time.Time `json:"last_success_at,omitempty"`
	LastVerifiedAt    *time.Time `json:"last_verified_at,omitempty"`
	// TenderCount is how many published tenders this source currently backs.
	TenderCount int `json:"tender_count"`
}
