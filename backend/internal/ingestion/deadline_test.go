package ingestion

import (
	"strings"
	"testing"
)

func TestExtractDeadlineRealNoticeLayouts(t *testing.T) {
	cases := []struct {
		name      string
		text      string
		wantPKT   string // "2006-01-02 15:04" in PKT, "" for no candidate
		wantConf  float64
		wantExact bool
	}{
		{
			name: "label and value on one line",
			text: `CAPITAL DEVELOPMENT AUTHORITY
NOTICE INVITING TENDER
Name of Work: Construction of Water Tank
Closing Date & Time: 18/12/2026 11:00 AM`,
			wantPKT:   "2026-12-18 11:00",
			wantConf:  0.95,
			wantExact: true,
		},
		{
			name: "stacked label over value",
			text: `Bid submission deadline
28 December 2026 at 1430 hours
Bids will be opened the same day.`,
			wantPKT:   "2026-12-28 14:30",
			wantConf:  0.78, // phrase weight x next-line discount
			wantExact: true,
		},
		{
			name:      "prose sentence",
			text:      `Sealed bids must be received by 05 Jan, 2027 in the office of the Director.`,
			wantPKT:   "2027-01-05 00:00",
			wantConf:  0.69, // date-only evidence is discounted
			wantExact: false,
		},
		{
			name:     "urdu keyword",
			text:     `آخری تاریخ جمع کروانے کی 20 دسمبر 2026 ہے`,
			wantPKT:  "2026-12-20 00:00",
			wantConf: 0.9,
		},
		{
			name: "extension wording must not be mistaken for a deadline",
			text: `This is to inform that no extension in closing date will be granted.
Original closing date was 10/12/2026.`,
			wantPKT: "",
		},
		{
			name: "publication date is not a deadline",
			text: `Date of Issue: 01/12/2026
Tender documents may be obtained from the office.`,
			wantPKT: "",
		},
		{
			name: "two deadlines: the stronger phrase wins",
			text: `Due date: 30/12/2026
Last date for submission of bids: 02/01/2027 at 1130 hours`,
			wantPKT:   "2027-01-02 11:30",
			wantConf:  1.0,
			wantExact: true,
		},
		{
			name:    "empty text",
			text:    "",
			wantPKT: "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ExtractDeadline(c.text)
			if c.wantPKT == "" {
				if got.Date.Precision != PrecisionUnknown {
					t.Fatalf("expected no candidate, got %v (%q)", got.Date.Time, got.Evidence)
				}
				return
			}
			if got.Date.Precision == PrecisionUnknown {
				t.Fatalf("no deadline found in %q", c.text)
			}
			if form := got.Date.Time.In(PKT).Format("2006-01-02 15:04"); form != c.wantPKT {
				t.Fatalf("deadline = %s, want %s (evidence %q)", form, c.wantPKT, got.Evidence)
			}
			if got.Confidence < c.wantConf-0.001 {
				t.Fatalf("confidence = %.2f, want >= %.2f", got.Confidence, c.wantConf)
			}
			if c.wantExact && got.Date.Precision != PrecisionExact {
				t.Fatalf("precision = %s, want exact", got.Date.Precision)
			}
			if !c.wantExact && c.wantPKT != "" && got.Date.Precision != PrecisionDateOnly {
				t.Fatalf("precision = %s, want date_only", got.Date.Precision)
			}
		})
	}
}

func TestExtractDeadlineRejectsAbsurdYears(t *testing.T) {
	got := ExtractDeadline("Closing date: 05/06/1998")
	if got.Date.Precision != PrecisionUnknown {
		t.Fatalf("a 1998 deadline is a data error, not a candidate: %v", got.Date.Time)
	}
}

func TestExtractDeadlineIgnoresReferenceNumbers(t *testing.T) {
	// Reference numbers look like dates to a naive parser; they must not be
	// picked up as deadlines.
	got := ExtractDeadline("Tender No. CDA/2026/12345\nClosing date to be announced later.")
	if got.Date.Precision != PrecisionUnknown {
		t.Fatalf("found a phantom deadline: %v", got.Date.Time)
	}
}

func TestExtractDeadlineIsStable(t *testing.T) {
	text := strings.Repeat("Closing Date & Time: 18/12/2026 11:00 AM\n", 3)
	first := ExtractDeadline(text)
	second := ExtractDeadline(text)
	if first.Date.Time != second.Date.Time {
		t.Fatal("extraction is not deterministic")
	}
}
