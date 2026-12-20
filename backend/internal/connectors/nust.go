package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/tenderradar/backend/internal/sources"
	"golang.org/x/net/html"
)

// NUST publishes deadline-extension tables: one row per works package, with
// the old and the new closing date-time. Every row is therefore an extension
// notice, and both timestamps are machine-readable — which makes this the
// connector that proves PKT→UTC handling end to end.
const (
	NUSTCode       = "nust"
	NUSTListingURL = "https://nust.edu.pk/tender/tenders-at-nust-campus-quetta/"
	NUSTBaseURL    = "https://nust.edu.pk"
)

type NUSTSource struct {
	client     *sources.Client
	listingURL string
}

func NewNUST(client *sources.Client) *NUSTSource {
	return &NUSTSource{client: client, listingURL: NUSTListingURL}
}

func (s *NUSTSource) Code() string { return NUSTCode }
func (s *NUSTSource) Name() string { return "National University of Sciences and Technology" }

func (s *NUSTSource) Fetch(ctx context.Context, since time.Time) ([]sources.RawTender, error) {
	resp, err := s.client.Get(ctx, s.listingURL)
	if err != nil {
		return nil, fmt.Errorf("nust listing: %w", err)
	}
	tenders, err := ParseNUSTListing(resp.Body, s.listingURL)
	if err != nil {
		return nil, fmt.Errorf("nust parse: %w", err)
	}
	return filterSince(tenders, since), nil
}

func (s *NUSTSource) FetchDetails(ctx context.Context, externalID string) (*sources.RawTender, error) {
	resp, err := s.client.Get(ctx, s.listingURL)
	if err != nil {
		return nil, err
	}
	all, err := ParseNUSTListing(resp.Body, NUSTBaseURL)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].ExternalID == externalID {
			return &all[i], nil
		}
	}
	return nil, fmt.Errorf("nust: external id %q not found", externalID)
}

func (s *NUSTSource) HealthCheck(ctx context.Context) error {
	resp, err := s.client.Get(ctx, s.listingURL)
	if err != nil {
		return err
	}
	tenders, err := ParseNUSTListing(resp.Body, s.listingURL)
	if err != nil {
		return err
	}
	if len(tenders) == 0 {
		return fmt.Errorf("nust: table parsed to zero rows — markup may have changed")
	}
	return nil
}

// ParseNUSTListing reads the first table on the page and maps columns by their
// header text, so a column reorder does not silently swap dates.
func ParseNUSTListing(body []byte, pageURL string) ([]sources.RawTender, error) {
	doc, err := parseHTML(body)
	if err != nil {
		return nil, err
	}
	table := firstByTag(doc, "table")
	if table == nil {
		return nil, fmt.Errorf("nust: no table on page")
	}

	// Collect every row first. NUST marks the serial column with <th> even in
	// data rows, so "a row containing <th>" cannot identify the header; the
	// header is the row that names the closing-date columns.
	var rows [][]string
	for _, tr := range findByTag(table, "tr") {
		var cells []string
		for c := tr.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode || (c.Data != "th" && c.Data != "td") {
				continue
			}
			cells = append(cells, text(c))
		}
		if len(cells) > 0 {
			rows = append(rows, cells)
		}
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("nust: table has no rows")
	}

	// Pass 1: the header is the row that names a "new closing" column.
	headerIdx := -1
	for i, cells := range rows {
		for _, cell := range cells {
			if strings.Contains(strings.ToLower(cell), "new closing") {
				headerIdx = i
				break
			}
		}
		if headerIdx >= 0 {
			break
		}
	}
	if headerIdx < 0 {
		return nil, fmt.Errorf("nust: no header row naming a new closing date")
	}

	// Pass 2: map columns from that header row.
	descCol, newCloseCol, oldCloseCol := -1, -1, -1
	for j, cell := range rows[headerIdx] {
		l := strings.ToLower(cell)
		switch {
		case strings.Contains(l, "new closing"):
			newCloseCol = j
		case strings.Contains(l, "old closing"):
			oldCloseCol = j
		case strings.Contains(l, "description") || strings.Contains(l, "work"):
			descCol = j
		}
	}
	if descCol < 0 || newCloseCol < 0 {
		return nil, fmt.Errorf("nust: header row missing columns (desc=%d new=%d)", descCol, newCloseCol)
	}
	rows = rows[headerIdx+1:]

	now := time.Now().UTC()
	out := make([]sources.RawTender, 0, len(rows))
	for _, cells := range rows {
		if descCol >= len(cells) || newCloseCol >= len(cells) {
			continue
		}
		title := strings.TrimSpace(cells[descCol])
		if title == "" {
			continue
		}
		raw := sources.RawTender{
			SourceCode:      NUSTCode,
			OrganizationRaw: "National University of Sciences and Technology",
			Title:           title,
			SourceURL:       pageURL,
			ClosingRaw:      strings.TrimSpace(cells[newCloseCol]),
			NoticeTypeRaw:   "date extension", // every row of this table is an extension notice
			FetchedAt:       now,
			Extra:           map[string]string{},
		}
		if oldCloseCol >= 0 && oldCloseCol < len(cells) {
			raw.Extra["old_closing"] = strings.TrimSpace(cells[oldCloseCol])
		}
		raw.ExternalID = nustExternalID(title, raw.Extra["old_closing"])
		out = append(out, raw)
	}
	return out, nil
}

// nustExternalID hashes the row content: the page has no per-row anchor, and
// the row itself is the only stable identity the portal offers.
func nustExternalID(title, oldClosing string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(title) + "|" + oldClosing))
	return "nust-" + hex.EncodeToString(sum[:8])
}
