package connectors

import (
	"os"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/ingestion"
)

func TestParseNUSTListingGolden(t *testing.T) {
	body, err := os.ReadFile("fixtures/nust_listing.html")
	if err != nil {
		t.Fatal(err)
	}
	tenders, err := ParseNUSTListing(body, NUSTListingURL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tenders) == 0 {
		t.Fatal("no rows parsed")
	}
	for i := range tenders {
		tenders[i].FetchedAt = time.Time{}
	}
	golden(t, "nust_expected.json", tenders)
}

func TestParseNUSTListingInvariants(t *testing.T) {
	body, err := os.ReadFile("fixtures/nust_listing.html")
	if err != nil {
		t.Fatal(err)
	}
	tenders, err := ParseNUSTListing(body, NUSTListingURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tn := range tenders {
		if tn.ClosingRaw == "" {
			t.Errorf("%q lost its closing date — the whole value of this source is the deadline", tn.Title)
		}
		// Every row must survive the normaliser with an exact, PKT-correct
		// closing time; if this breaks, our date layer regressed.
		closing, opening := ingestion.ParseClosingOpening(tn.ClosingRaw)
		if closing.Precision != ingestion.PrecisionExact {
			t.Errorf("%q closing %q parsed as %s", tn.Title, tn.ClosingRaw, closing.Precision)
		}
		if opening.Precision != ingestion.PrecisionUnknown && opening.Time.Before(closing.Time) {
			t.Errorf("%q opens before it closes", tn.Title)
		}
		if tn.NoticeTypeRaw != "date extension" {
			t.Errorf("%q is not flagged as an extension notice", tn.Title)
		}
	}
}

func TestNUSTExternalIDsAreStable(t *testing.T) {
	body, err := os.ReadFile("fixtures/nust_listing.html")
	if err != nil {
		t.Fatal(err)
	}
	first, err := ParseNUSTListing(body, NUSTListingURL)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ParseNUSTListing(body, NUSTListingURL)
	if err != nil {
		t.Fatal(err)
	}
	for i := range first {
		if first[i].ExternalID != second[i].ExternalID {
			t.Fatalf("row %d id changed between identical parses: %s vs %s",
				i, first[i].ExternalID, second[i].ExternalID)
		}
	}
}
