// Package sources defines the connector contract and the shared HTTP client
// that every connector must use. Connectors are deliberately dumb: they fetch
// and map fields, and nothing else. All politeness, safety and persistence
// lives in this package so no connector can opt out of it.
package sources

import (
	"context"
	"time"
)

// RawDocument is a document link discovered on a listing or detail page.
type RawDocument struct {
	DocType     string // notice | bidding_doc | corrigendum | boq | advertisement
	Title       string
	URL         string
	ContentType string
}

// RawTender is the un-normalised record a connector produces. Field types are
// strings on purpose: the connector must not invent formatting decisions that
// belong to the normaliser (PKT→UTC, enum mapping, currency parsing).
type RawTender struct {
	SourceCode       string
	ExternalID       string
	SourceURL        string
	Title            string
	ReferenceNumber  string
	OrganizationRaw  string
	IssuingOfficeRaw string
	ProjectLocation  string
	CategoryRaw      string
	ProcurementType  string
	NoticeTypeRaw    string
	TenderNature     string
	Description      string
	PublishedRaw     string
	ClosingRaw       string
	BidOpeningRaw    string
	StatusRaw        string
	EstimatedValue   string
	BidSecurityRaw   string
	Documents        []RawDocument
	Extra            map[string]string

	// RawBody is the exact bytes this record was parsed from. It is persisted
	// to storage *before* parsing (spec §2.1 step 3) so parsers can be replayed.
	RawBody        []byte
	RawContentType string
	FetchedAt      time.Time
}

// TenderSource is implemented by every connector (spec §4).
type TenderSource interface {
	Code() string
	Name() string
	// Fetch lists tenders published since `since`. Implementations should ask
	// for a slightly wider window than `since` and let the deduplicator sort
	// out the overlap.
	Fetch(ctx context.Context, since time.Time) ([]RawTender, error)
	// FetchDetails re-reads one record, used by the re-check job.
	FetchDetails(ctx context.Context, externalID string) (*RawTender, error)
	// HealthCheck verifies the source is reachable and its markup is recognisable.
	HealthCheck(ctx context.Context) error
}

// FetchResult summarises one snapshot + parse cycle, for source_sync_logs.
type FetchResult struct {
	Fetched   int
	Bytes     int64
	Snapshots int
	Skipped   int
}
