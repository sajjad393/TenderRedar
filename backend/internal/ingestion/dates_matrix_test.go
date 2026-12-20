package ingestion

import (
	"testing"
	"time"
)

// The spec §10 "date parsing" row: a table of the formats the portals actually
// emit, plus the invariants that keep a deadline honest once it reaches the
// database. TestParseDateRealWorldFormats covers the layouts themselves; this
// file covers the three properties those layouts must preserve.

// TestDateOnlyMeansMidnightPakistan checks that a notice saying "15 Dec, 2026"
// with no time is stored as the start of that day in Pakistan — not as the start
// of that day in UTC, which is five hours later and shows the wrong calendar day
// to the reader.
func TestDateOnlyMeansMidnightPakistan(t *testing.T) {
	cases := []struct{ raw, wantDay string }{
		{"15 Dec, 2026", "2026-12-15"},
		{"15 December 2026", "2026-12-15"},
		{"16/12/2026", "2026-12-16"},
		{"2027-01-01", "2027-01-01"},
		{"25th January 2027", "2027-01-25"},
	}

	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			got := ParseDate(c.raw)
			if got.Precision != PrecisionDateOnly {
				t.Fatalf("precision = %q, want date_only", got.Precision)
			}
			// The stored value is UTC; the day a reader sees is the PKT day.
			if day := got.Time.In(PKT).Format("2006-01-02"); day != c.wantDay {
				t.Fatalf("PKT day = %s, want %s (UTC stored as %s)",
					day, c.wantDay, got.Time.Format(time.RFC3339))
			}
			if h, m, s := got.Time.In(PKT).Clock(); h != 0 || m != 0 || s != 0 {
				t.Fatalf("date-only time should be midnight PKT, got %02d:%02d:%02d", h, m, s)
			}
			// And it must be stored 19:00Z the previous day, never 00:00Z.
			if got.Time.Hour() != 19 || got.Time.Day() != got.Time.In(PKT).AddDate(0, 0, -1).Day() {
				t.Fatalf("UTC value = %s, want 19:00Z of the preceding day", got.Time.Format(time.RFC3339))
			}
		})
	}
}

// TestDayFirstIsUnambiguous guards the one ambiguity every Pakistani portal
// shares: 03/10/2026 is 3 October, not 10 March. Getting this backwards moves a
// deadline by seven months and is invisible in a passing build.
func TestDayFirstIsUnambiguous(t *testing.T) {
	got := ParseDate("03/10/2026")
	if got.Precision != PrecisionDateOnly {
		t.Fatalf("precision = %q", got.Precision)
	}
	if day := got.Time.In(PKT).Format("2006-01-02"); day != "2026-10-03" {
		t.Fatalf("03/10/2026 parsed as %s, want 2026-10-03 (day-first)", day)
	}

	// The same rule for a two-digit month and a single-digit day.
	if day := ParseDate("9/2/2027").Time.In(PKT).Format("2006-01-02"); day != "2027-02-09" {
		t.Fatalf("9/2/2027 parsed as %s, want 2027-02-09", day)
	}
	// An impossible day-first date must fail rather than be re-read as
	// month-first: 25 cannot be a month.
	if got := ParseDate("25/13/2026"); got.Precision != PrecisionUnknown {
		t.Fatalf("25/13/2026 accepted as %s", got.Time.Format(time.RFC3339))
	}
}

// TestPakistanTimeHasNoDST pins the assumption every conversion in the system
// rests on. If tzdata ever gained a DST rule for Karachi, deadlines would shift
// by an hour twice a year and every stored timestamp would be suspect.
func TestPakistanTimeHasNoDST(t *testing.T) {
	winter := ParseDate("15 Jan 2027 11:00 AM")
	summer := ParseDate("15 Jul 2027 11:00 AM")
	if winter.Precision != PrecisionExact || summer.Precision != PrecisionExact {
		t.Fatalf("precision = %q/%q", winter.Precision, summer.Precision)
	}
	if _, wOff := winter.Time.In(PKT).Zone(); wOff != 5*3600 {
		t.Fatalf("January offset = %d, want 18000", wOff)
	}
	if _, sOff := summer.Time.In(PKT).Zone(); sOff != 5*3600 {
		t.Fatalf("July offset = %d, want 18000 (no DST)", sOff)
	}
	// 11:00 PKT is 06:00Z all year round.
	if got := summer.Time.Format(time.RFC3339); got != "2027-07-15T06:00:00Z" {
		t.Fatalf("summer 11:00 PKT stored as %s, want 2027-07-15T06:00:00Z", got)
	}
}

// TestPrecisionSurvivesNormalisation checks the enum reaches the tender that
// gets written: a date_only deadline must not be silently upgraded to exact,
// because the detail page shows the time only when the portal gave one.
func TestPrecisionSurvivesNormalisation(t *testing.T) {
	org := Organization{ID: "00000000-0000-0000-0000-000000000000", Slug: "cda", City: "Islamabad"}
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	raw := rawFor("Capital Development Authority", "TESTQ Supply of Uniforms", "Islamabad", "15 Dec, 2026", "30 Dec, 2026")
	tender, _ := Normalize(raw, org, now)
	if tender.PublicationPrecision != PrecisionDateOnly || tender.ClosingPrecision != PrecisionDateOnly {
		t.Fatalf("precision = %q/%q, want date_only/date_only",
			tender.PublicationPrecision, tender.ClosingPrecision)
	}

	timed := rawFor("Capital Development Authority", "TESTQ Supply of Uniforms", "Islamabad",
		"15 Dec, 2026", "30 Dec, 2026 11:00 AM")
	tender, _ = Normalize(timed, org, now)
	if tender.ClosingPrecision != PrecisionExact {
		t.Fatalf("closing precision = %q, want exact for a stated time", tender.ClosingPrecision)
	}
	if got := tender.ClosingDate.Format(time.RFC3339); got != "2026-12-30T06:00:00Z" {
		t.Fatalf("closing = %s, want 2026-12-30T06:00:00Z", got)
	}

	// An unparseable closing date keeps the record but marks it unknown, so the
	// record is not published as if it had a deadline.
	broken := rawFor("Capital Development Authority", "TESTQ Supply of Uniforms", "Islamabad", "15 Dec, 2026", "as per schedule")
	tender, warns := Normalize(broken, org, now)
	if tender.ClosingPrecision != PrecisionUnknown {
		t.Fatalf("closing precision = %q, want unknown", tender.ClosingPrecision)
	}
	if len(warns) == 0 {
		t.Fatal("an unreadable deadline must raise a warning")
	}
}
