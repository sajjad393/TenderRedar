package ingestion

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The labelled set behind the accuracy numbers quoted in the README lives in
// tests/accuracy. This file holds it to the same standard as the rest of the
// suite: a number in a document that nothing checks will rot the first time a
// layout is edited.

type labelRecord struct {
	ID           string `json:"id"`
	Provenance   string `json:"provenance"`
	Source       string `json:"source"`
	OrgRaw       string `json:"org_raw"`
	Title        string `json:"title"`
	PublishedRaw string `json:"published_raw"`
	ClosingRaw   string `json:"closing_raw"`
	URL          string `json:"url"`
}

type labelExpect struct {
	ID       string `json:"id"`
	OrgSlug  string `json:"org_slug"`
	Closing  string `json:"closing"`
	URL      string `json:"url"`
	DupGroup string `json:"dup_group"`
}

func loadLabelledSet(t *testing.T) ([]labelRecord, map[string]labelExpect) {
	t.Helper()
	dir := filepath.Join("..", "..", "tests", "accuracy")

	read := func(name string) [][]byte {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		var lines [][]byte
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if line := strings.TrimSpace(sc.Text()); line != "" {
				lines = append(lines, []byte(line))
			}
		}
		return lines
	}

	var records []labelRecord
	for _, line := range read("records.jsonl") {
		var r labelRecord
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatalf("records.jsonl: %v", err)
		}
		records = append(records, r)
	}
	labels := map[string]labelExpect{}
	for _, line := range read("labels.jsonl") {
		var l labelExpect
		if err := json.Unmarshal(line, &l); err != nil {
			t.Fatalf("labels.jsonl: %v", err)
		}
		labels[l.ID] = l
	}
	return records, labels
}

// TestLabelledSetIsWellFormed keeps the set itself honest: exactly one hundred
// records, one label each, and a label file that cannot silently drift out of
// step with the records it describes.
func TestLabelledSetIsWellFormed(t *testing.T) {
	records, labels := loadLabelledSet(t)

	if len(records) != 100 {
		t.Fatalf("set has %d records, want 100", len(records))
	}
	if len(labels) != len(records) {
		t.Fatalf("%d labels for %d records", len(labels), len(records))
	}

	seen := map[string]bool{}
	provenance := map[string]int{}
	for _, r := range records {
		if seen[r.ID] {
			t.Fatalf("duplicate id %q", r.ID)
		}
		seen[r.ID] = true
		provenance[r.Provenance]++

		l, ok := labels[r.ID]
		if !ok {
			t.Fatalf("%s has no label", r.ID)
		}
		if l.OrgSlug == "" {
			t.Errorf("%s: label has no organisation", r.ID)
		}
		if l.URL != r.URL {
			t.Errorf("%s: the label and the record disagree about the original URL (%q vs %q)",
				r.ID, l.URL, r.URL)
		}
		if !strings.HasPrefix(r.URL, "https://") {
			t.Errorf("%s: original URL is not https: %q", r.ID, r.URL)
		}
		if r.Provenance != "real" && r.Provenance != "curated" {
			t.Errorf("%s: provenance %q must be real or curated", r.ID, r.Provenance)
		}
	}
	// Both kinds must be present: a set of only curated cases measures my own
	// imagination, a set of only captured notices cannot cover the formats the
	// live portals did not happen to publish that day.
	if provenance["real"] == 0 || provenance["curated"] == 0 {
		t.Fatalf("provenance mix is %v, want both real and curated records", provenance)
	}
	t.Logf("labelled set: %d real, %d curated", provenance["real"], provenance["curated"])
}

// TestLabelledSetDeadlinesParse is the deadline half of the accuracy claim. It
// covers every record in the set, including the fifty-odd CDA notices that state
// no deadline: those must come back unset rather than guessed.
func TestLabelledSetDeadlinesParse(t *testing.T) {
	records, labels := loadLabelledSet(t)

	var stated, unstated int
	for _, r := range records {
		want := labels[r.ID].Closing
		got := ParseDate(r.ClosingRaw)
		day := ""
		if !got.Time.IsZero() {
			day = got.Time.In(PKT).Format("2006-01-02")
		}
		if day != want {
			t.Errorf("%s (%s): %q parsed to %q, want %q", r.ID, r.Provenance, r.ClosingRaw, day, want)
		}
		if want == "" {
			unstated++
		} else {
			stated++
		}
	}
	t.Logf("deadlines: %d stated, %d unstated (all matched)", stated, unstated)
	if stated < 40 {
		t.Fatalf("only %d records state a deadline; the deadline claim would be too thin", stated)
	}
}

// TestLabelledSetHasNoSpuriousMerges is the duplicate-rate half. It applies the
// production rule — near-identical title plus compatible deadline — to every pair
// in the set and requires that no two separately-labelled notices collide.
func TestLabelledSetHasNoSpuriousMerges(t *testing.T) {
	records, labels := loadLabelledSet(t)

	closing := func(r labelRecord) *time.Time {
		p := ParseDate(r.ClosingRaw)
		if p.Time.IsZero() {
			return nil
		}
		return &p.Time
	}

	var pairs int
	for i := 0; i < len(records); i++ {
		for j := i + 1; j < len(records); j++ {
			a, b := records[i], records[j]
			pairs++
			if TitleSimilarity(a.Title, b.Title) < AutoMergeThreshold {
				continue
			}
			if !DeadlinesAgree(closing(a), closing(b)) {
				continue
			}
			if labels[a.ID].DupGroup != "" && labels[a.ID].DupGroup == labels[b.ID].DupGroup {
				continue // a labelled duplicate, correctly merged
			}
			t.Errorf("spurious merge: %q (%s) vs %q (%s) — both labelled as distinct notices",
				a.Title, a.ID, b.Title, b.ID)
		}
	}
	t.Logf("%d pairs examined", pairs)
}
