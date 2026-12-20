package connectors

import (
	"os"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/sources"
)

func mustParsePKT(t *testing.T, v string) time.Time {
	t.Helper()
	parsed, err := time.ParseInLocation("2006-01-02 15:04", v, ingestion.PKT)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestParseCDAListingGolden(t *testing.T) {
	body, err := os.ReadFile("fixtures/cda_listing.html")
	if err != nil {
		t.Fatal(err)
	}
	tenders, err := ParseCDAListing(body, CDABaseURL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tenders) == 0 {
		t.Fatal("no tenders parsed")
	}
	// FetchedAt is wall-clock; zero it so the golden file stays deterministic.
	for i := range tenders {
		tenders[i].FetchedAt = time.Time{}
	}
	golden(t, "cda_expected.json", tenders)
}

func TestParseCDAListingInvariants(t *testing.T) {
	body, err := os.ReadFile("fixtures/cda_listing.html")
	if err != nil {
		t.Fatal(err)
	}
	tenders, err := ParseCDAListing(body, CDABaseURL)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tn := range tenders {
		if tn.Title == "" {
			t.Error("empty title")
		}
		if tn.ExternalID == "" {
			t.Errorf("%q has no external id", tn.Title)
		}
		if seen[tn.ExternalID] {
			t.Errorf("duplicate external id %q in one page — dedup would collapse distinct tenders", tn.ExternalID)
		}
		seen[tn.ExternalID] = true
		if tn.SourceURL == "" {
			t.Errorf("%q has no source URL — every public record must cite its source", tn.Title)
		}
		if tn.SourceCode != CDACode {
			t.Errorf("source code = %q", tn.SourceCode)
		}
		if len(tn.Documents) == 0 {
			t.Errorf("%q has no advertisement PDF", tn.Title)
		}
		for _, d := range tn.Documents {
			if d.DocType == "" || d.URL == "" {
				t.Errorf("%q has an incomplete document %+v", tn.Title, d)
			}
		}
	}
}

func TestParseCDAListingAgainstRealPage(t *testing.T) {
	if os.Getenv("TR_LIVE_TESTS") == "" {
		t.Skip("set TR_LIVE_TESTS=1 to hit the live CDA portal")
	}
	// Guard: markup drift is the main risk with HTML scraping, so the live test
	// asserts a plausible row count rather than exact content.
	tenders, err := ParseCDAListing(mustFetch(t, CDAListingURL), CDABaseURL)
	if err != nil {
		t.Fatalf("live parse: %v", err)
	}
	if len(tenders) < 10 {
		t.Fatalf("only %d rows parsed from the live listing", len(tenders))
	}
	t.Logf("live CDA rows: %d, first: %s", len(tenders), tenders[0].Title)
}

func TestFilterSinceKeepsSameDayDateOnly(t *testing.T) {
	// "18 Dec, 2026" is published all day; a poll at 21:00 PKT must not drop it
	// just because its parsed timestamp is 00:00 PKT.
	since := mustParsePKT(t, "2026-12-18 21:00")
	rows := []sources.RawTender{
		{ExternalID: "same-day", PublishedRaw: "18 Dec, 2026"},
		{ExternalID: "old", PublishedRaw: "16 Dec, 2026"},
		{ExternalID: "no-date"},
	}
	got := filterSince(rows, since)
	if len(got) != 2 {
		t.Fatalf("kept %d rows: %+v", len(got), got)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ExternalID)
	}
	if ids[0] != "same-day" || ids[1] != "no-date" {
		t.Fatalf("kept %v, want same-day + no-date", ids)
	}
}
