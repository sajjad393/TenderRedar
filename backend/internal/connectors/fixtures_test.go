package connectors

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/sources"
)

// A fixture is only worth keeping if a test reads it. These tests make the
// fixture directory self-policing: an orphan file, a stale golden, a capture
// that still holds somebody's phone number, or a parser that quietly returns
// zero records all fail the build.

type fixtureCase struct {
	name   string
	html   string
	golden string
	parse  func([]byte, string) ([]sources.RawTender, error)
	base   string
}

func fixtureCases() []fixtureCase {
	return []fixtureCase{
		{
			name: "cda 2026-12-19 (8 notices trimmed from an 880-notice page)",
			// The base is the URL the fetcher actually requests, so the goldens
			// match what production records as SourceURL.
			html: "cda_listing_2026_12_19.html", golden: "cda_2026_12_19_expected.json",
			parse: ParseCDAListing, base: CDAListingURL,
		},
		{
			name: "cda (original hand-trimmed capture)", html: "cda_listing.html",
			golden: "cda_expected.json", parse: ParseCDAListing, base: CDABaseURL,
		},
		{
			name: "nust 2026-12-19", html: "nust_listing_2026_12_19.html",
			golden: "nust_2026_12_19_expected.json", parse: ParseNUSTListing, base: NUSTListingURL,
		},
		{
			name: "nust (original hand-trimmed capture)", html: "nust_listing.html",
			golden: "nust_expected.json", parse: ParseNUSTListing, base: NUSTListingURL,
		},
	}
}

// TestFixtureParsersMatchGolden is the spec §10 "Parser Fixture Tests" row: run
// each connector's mapper over a saved real-world page and compare the result.
func TestFixtureParsersMatchGolden(t *testing.T) {
	for _, tc := range fixtureCases() {
		t.Run(tc.html, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("fixtures", tc.html))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			tenders, err := tc.parse(body, tc.base)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if len(tenders) == 0 {
				t.Fatalf("%s parsed zero notices — the portal's markup has drifted", tc.html)
			}
			// FetchedAt is wall-clock; zero it so the golden stays deterministic.
			for i := range tenders {
				tenders[i].FetchedAt = time.Time{}
			}
			golden(t, tc.golden, tenders)
		})
	}
}

// TestEveryFixtureHasATest fails when someone adds a capture and forgets to
// wire it up — the exact mistake that makes a fixture directory misleading.
func TestEveryFixtureHasATest(t *testing.T) {
	used := map[string]bool{}
	for _, tc := range fixtureCases() {
		used[tc.html] = true
	}

	entries, err := os.ReadDir("fixtures")
	if err != nil {
		t.Fatalf("read fixtures dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".html") {
			continue
		}
		if !used[name] {
			t.Errorf("fixtures/%s exists but no test parses it — add it to fixtureCases() "+
				"or delete it", name)
		}
	}
}

// TestFixtureManifestsAreComplete checks the capture provenance sidecar that
// cmd/fixture writes. Without it a fixture is an anonymous blob of HTML.
func TestFixtureManifestsAreComplete(t *testing.T) {
	for _, tc := range fixtureCases() {
		meta := strings.TrimSuffix(tc.html, ".html") + ".meta.json"
		path := filepath.Join("fixtures", meta)
		body, err := os.ReadFile(path)
		if err != nil {
			// The two original captures predate the tool; they are pinned by
			// their golden files and by name. Everything newer must have one.
			if strings.Contains(tc.html, "2026_12_19") {
				t.Errorf("%s has no manifest: %v", tc.html, err)
			}
			continue
		}
		text := string(body)
		for _, field := range []string{`"origin"`, `"raw_sha256"`, `"captured_at"`, `"file"`} {
			if !strings.Contains(text, field) {
				t.Errorf("fixtures/%s is missing %s", meta, field)
			}
		}
	}
}

var (
	fixtureEmailRE = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	fixturePhoneRE = regexp.MustCompile(`(?:\+92[\s\-]?|0)(?:\d{2,3})[\s\-]?\d{3}[\s\-]?\d{4}`)
	fixtureCNICRE  = regexp.MustCompile(`\b\d{5}-\d{7}-\d\b`)
)

// TestFixturesCarryNoPII guards the repository, not the parser: a portal page
// listing a procurement officer's mobile number must not be committed.
func TestFixturesCarryNoPII(t *testing.T) {
	entries, err := os.ReadDir("fixtures")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".html") {
			continue
		}
		body, err := os.ReadFile(filepath.Join("fixtures", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		// The placeholder text contains the words, not the patterns, so this
		// only fires on real data.
		if m := fixtureCNICRE.Find(body); m != nil {
			t.Errorf("fixtures/%s contains a CNIC: %s", e.Name(), m)
		}
		if m := fixtureEmailRE.Find(body); m != nil {
			t.Errorf("fixtures/%s contains an email address: %s", e.Name(), m)
		}
		if m := fixturePhoneRE.Find(body); m != nil {
			t.Errorf("fixtures/%s contains a phone number: %s", e.Name(), m)
		}
	}
}

// TestParsersFailLoudlyOnDOMDrift is the acceptance criterion behind 10.2: when
// a portal changes its markup the run must fail with a clear error, not report
// "0 tenders found" and look like a quiet day.
func TestParsersFailLoudlyOnDOMDrift(t *testing.T) {
	cda, err := os.ReadFile(filepath.Join("fixtures", "cda_listing_2026_12_19.html"))
	if err != nil {
		t.Fatal(err)
	}
	nust, err := os.ReadFile(filepath.Join("fixtures", "nust_listing_2026_12_19.html"))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		body  []byte
		parse func([]byte, string) ([]sources.RawTender, error)
		base  string
	}{
		{
			// The class rename that Bootstrap 6 would cause.
			name:  "cda: list-group-item renamed",
			body:  regexp.MustCompile(`list-group-item`).ReplaceAll(cda, []byte("list-item-v2")),
			parse: ParseCDAListing, base: CDABaseURL,
		},
		{
			name:  "cda: page replaced by an error page",
			body:  []byte(`<html><body><h1>503 Service Unavailable</h1></body></html>`),
			parse: ParseCDAListing, base: CDABaseURL,
		},
		{
			name:  "nust: javascript-only shell",
			body:  []byte(`<html><body><div id="root"></div><script src="/app.js"></script></body></html>`),
			parse: ParseNUSTListing, base: NUSTBaseURL,
		},
		{
			name:  "nust: table markup replaced by divs",
			body:  regexp.MustCompile(`(?i)<(/?)(table|tbody|thead|tr|td|th)`).ReplaceAll(nust, []byte("<$1div")),
			parse: ParseNUSTListing, base: NUSTBaseURL,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenders, err := tc.parse(tc.body, tc.base)
			if err == nil && len(tenders) == 0 {
				t.Fatal("parser returned no records and no error: drift would look like an empty portal")
			}
			if err == nil && len(tenders) > 0 {
				t.Fatalf("parser invented %d records from markup it should not understand", len(tenders))
			}
			if !strings.Contains(err.Error(), "no ") {
				t.Errorf("error should name what it could not find, got: %v", err)
			}
		})
	}
}
