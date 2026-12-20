package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/sources"
)

// CDA publishes every notice as a row of a single long listing page. The rows
// carry a title, a publication date and a PDF advertisement; the closing date
// only exists inside the scanned PDF, so we deliberately leave it unknown
// rather than guess (deadline accuracy is a hard QA gate in §6).
const (
	CDACode       = "cda"
	CDAListingURL = "https://www.cda.gov.pk/tenders"
	CDABaseURL    = "https://www.cda.gov.pk"
)

type CDASource struct {
	client     *sources.Client
	listingURL string
}

func NewCDA(client *sources.Client) *CDASource {
	return &CDASource{client: client, listingURL: CDAListingURL}
}

func (s *CDASource) Code() string { return CDACode }
func (s *CDASource) Name() string { return "Capital Development Authority" }

func (s *CDASource) Fetch(ctx context.Context, since time.Time) ([]sources.RawTender, error) {
	resp, err := s.client.Get(ctx, s.listingURL)
	if err != nil {
		return nil, fmt.Errorf("cda listing: %w", err)
	}
	tenders, err := ParseCDAListing(resp.Body, CDABaseURL)
	if err != nil {
		return nil, fmt.Errorf("cda parse: %w", err)
	}
	return filterSince(tenders, since), nil
}

func (s *CDASource) FetchDetails(ctx context.Context, externalID string) (*sources.RawTender, error) {
	// The listing is the only machine-readable index; individual notices are
	// PDFs. A re-check therefore re-reads the listing and picks the row out.
	resp, err := s.client.Get(ctx, s.listingURL)
	if err != nil {
		return nil, err
	}
	all, err := ParseCDAListing(resp.Body, CDABaseURL)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].ExternalID == externalID {
			return &all[i], nil
		}
	}
	return nil, fmt.Errorf("cda: external id %q not found in listing", externalID)
}

func (s *CDASource) HealthCheck(ctx context.Context) error {
	resp, err := s.client.Get(ctx, s.listingURL)
	if err != nil {
		return err
	}
	tenders, err := ParseCDAListing(resp.Body, CDABaseURL)
	if err != nil {
		return err
	}
	if len(tenders) == 0 {
		return fmt.Errorf("cda: listing parsed to zero tenders — markup may have changed")
	}
	return nil
}

// ParseCDAListing maps the CDA listing markup onto raw tenders. It is exported
// so golden-fixture tests can run without touching the network.
func ParseCDAListing(body []byte, baseURL string) ([]sources.RawTender, error) {
	doc, err := parseHTML(body)
	if err != nil {
		return nil, err
	}
	items := findByClass(doc, "list-group-item")
	if len(items) == 0 {
		return nil, fmt.Errorf("cda: no list-group-item rows found")
	}

	now := time.Now().UTC()
	out := make([]sources.RawTender, 0, len(items))
	for _, item := range items {
		titleNode := firstByTag(item, "strong")
		if titleNode == nil {
			continue
		}
		title := text(titleNode)
		if title == "" {
			continue
		}

		raw := sources.RawTender{
			SourceCode:      CDACode,
			OrganizationRaw: "Capital Development Authority",
			Title:           title,
			FetchedAt:       now,
			Extra:           map[string]string{},
		}

		if small := firstByTag(item, "small"); small != nil {
			raw.PublishedRaw = text(small)
		}

		for _, l := range links(item) {
			href := absURL(baseURL, l[0])
			switch {
			case strings.Contains(href, "/storage/") || strings.HasSuffix(strings.ToLower(href), ".pdf"):
				raw.Documents = append(raw.Documents, sources.RawDocument{
					DocType: "advertisement",
					Title:   title,
					URL:     href,
				})
			case strings.Contains(href, "/tenders/"):
				raw.SourceURL = href
			}
		}

		if raw.SourceURL == "" {
			// No detail page: the PDF itself is the canonical address.
			for _, d := range raw.Documents {
				raw.SourceURL = d.URL
				break
			}
		}
		if raw.SourceURL == "" {
			continue // unaddressable row, nothing to cite
		}

		raw.ExternalID = cdaExternalID(raw.SourceURL)
		out = append(out, raw)
	}
	return out, nil
}

// cdaExternalID uses the detail page slug when there is one, otherwise the PDF
// file name, otherwise a short hash — always stable across re-fetches.
func cdaExternalID(u string) string {
	seg := lastPathSegment(u)
	seg = strings.TrimSuffix(seg, ".pdf")
	if seg == "" {
		sum := sha256.Sum256([]byte(u))
		return hex.EncodeToString(sum[:8])
	}
	return seg
}

// filterSince drops rows published before the requested window.
//
// Date-only publications are compared by calendar day, not by timestamp: a
// notice printed "18 Dec, 2026" is published all day on 18 Dec, so comparing
// it as 18 Dec 00:00 PKT would silently drop it from a "last 24 hours" poll.
// Rows with no publication date are always kept — it is better to re-check one
// record than to miss a new notice.
func filterSince(tenders []sources.RawTender, since time.Time) []sources.RawTender {
	if since.IsZero() {
		return tenders
	}
	sinceDay := since.In(ingestion.PKT).Format("2006-01-02")
	out := tenders[:0]
	for _, t := range tenders {
		if t.PublishedRaw == "" {
			out = append(out, t)
			continue
		}
		d := ingestion.ParseDate(t.PublishedRaw)
		switch d.Precision {
		case ingestion.PrecisionUnknown:
			out = append(out, t)
			continue
		case ingestion.PrecisionDateOnly:
			if d.Time.In(ingestion.PKT).Format("2006-01-02") < sinceDay {
				continue
			}
		default:
			if d.Time.Before(since) {
				continue
			}
		}
		out = append(out, t)
	}
	return out
}
