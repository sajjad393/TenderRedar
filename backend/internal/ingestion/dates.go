package ingestion

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// PKT is Pakistan Standard Time. Pakistan has not observed DST since 2009, so
// a fixed +05:00 zone is correct and avoids depending on tzdata being present
// in a scratch container.
var PKT = time.FixedZone("PKT", 5*60*60)

// Precision mirrors the date_precision enum.
type Precision string

const (
	PrecisionExact    Precision = "exact"
	PrecisionDateOnly Precision = "date_only"
	PrecisionUnknown  Precision = "unknown"
)

// ParsedDate is a normalised date plus how much we actually know about it.
type ParsedDate struct {
	Time      time.Time
	Precision Precision
	Raw       string
}

// layouts tried in order. Every literal is a real format seen on a Pakistani
// procurement portal (spec §5.2) or one of its close variants.
var dateLayouts = []struct {
	layout    string
	precision Precision
}{
	// "Jan 25, 2027 11:00 AM" — EPMS
	{"Jan 2, 2006 3:04 PM", PrecisionExact},
	{"Jan 2, 2006 15:04", PrecisionExact},
	{"January 2, 2006 3:04 PM", PrecisionExact},
	{"2 Jan 2006 3:04 PM", PrecisionExact},
	{"2 January 2006 15:04", PrecisionExact},
	{"2 January 2006 3:04 PM", PrecisionExact},
	{"2 January 2006 03:04 PM", PrecisionExact},
	{"2 Jan 2006 15:04", PrecisionExact},
	// "15 Dec, 2026" / "15 December 2026" — CDA. The same layouts with a time
	// appended are common on CDA detail pages ("30 Dec, 2026 11:00 AM"); without
	// them a close date that carries a receiving time fell through to unknown
	// and the tender was published with no deadline at all.
	{"2 Jan, 2006 3:04 PM", PrecisionExact},
	// "20 Dec 2026, 10:30 AM" — the comma on the other side of the year.
	// "Dec 28, 2026" — month first, no time (EPMS and PIMS both do this).
	{"Jan 2, 2006", PrecisionDateOnly},
	{"January 2, 2006", PrecisionDateOnly},
	// "28th Dec 2026 11 AM" — an hour with no minutes, which portals write when the
	// deadline is on the hour.
	{"2 Jan 2006 3 PM", PrecisionExact},
	{"2 January 2006 3 PM", PrecisionExact},
	{"Jan 2, 2006 3 PM", PrecisionExact},
	{"2 Jan 2006, 3:04 PM", PrecisionExact},
	{"2 January 2006, 3:04 PM", PrecisionExact},
	{"2 Jan 2006, 15:04", PrecisionExact},
	{"2 Jan, 2006 15:04", PrecisionExact},
	{"2 January, 2006 3:04 PM", PrecisionExact},
	{"2 January, 2006 15:04", PrecisionExact},
	{"2 Jan, 2006", PrecisionDateOnly},
	{"2 January, 2006", PrecisionDateOnly},
	{"2 Jan 2006", PrecisionDateOnly},
	{"2 January 2006", PrecisionDateOnly},
	// "03-10-2026 at 11:30AM" — PIMS
	{"02-01-2006 at 03:04PM", PrecisionExact},
	{"02-01-2006 at 15:04", PrecisionExact},
	{"02/01/2006 at 03:04PM", PrecisionExact},
	// "18/12/2026 11:00 AM" and "02/01/2027 at 1130 hours" — the date and time
	// forms Pakistani notices actually use after a "Closing Date" label.
	{"02/01/2006 3:04 PM", PrecisionExact},
	{"02/01/2006 03:04 PM", PrecisionExact},
	{"02/01/2006 15:04", PrecisionExact},
	{"02/01/2006 at 3:04 PM", PrecisionExact},
	{"02/01/2006 at 1504", PrecisionExact},
	{"02-01-2006 3:04 PM", PrecisionExact},
	{"02-01-2006 15:04", PrecisionExact},
	// "16/12/2026" — NUST (DD/MM/YYYY). Unpadded day and month ("9/2/2027") are
	// just as common in hand-entered notices, and were previously unparseable.
	{"2/1/2006 3:04 PM", PrecisionExact},
	{"2/1/2006 15:04", PrecisionExact},
	{"2/1/2006", PrecisionDateOnly},
	{"2-1-2006 3:04 PM", PrecisionExact},
	{"2-1-2006", PrecisionDateOnly},
	{"02/01/2006", PrecisionDateOnly},
	{"02-01-2006", PrecisionDateOnly},
	{"02.01.2006", PrecisionDateOnly},
	// ISO / database dumps
	{"2006-01-02 15:04:05", PrecisionExact},
	{"2006-01-02T15:04:05Z07:00", PrecisionExact},
	{"2006-01-02", PrecisionDateOnly},
	// "25 Jan 2027 1100 hrs"
	{"2 Jan 2006 1504", PrecisionExact},
	{"2 January 2006 1504", PrecisionExact},
	{"2 January 2006 at 1504", PrecisionExact},
	{"2 Jan 2006 at 1504", PrecisionExact},
	{"2 Jan 2006 at 3:04 PM", PrecisionExact},
	{"2 January 2006 at 3:04 PM", PrecisionExact},
	{"2 Jan 2006 1504 hrs", PrecisionExact},
}

var (
	spaceRe    = regexp.MustCompile(`\s+`)
	ordinalRe  = regexp.MustCompile(`(?i)\b(\d{1,2})(st|nd|rd|th)\b`)
	timeSuffix = regexp.MustCompile(`(?i)\s*(hrs|hours|pkt|pst)\s*$`)
	ampmRe     = regexp.MustCompile(`(?i)\b(am|pm)\b`)
	// "18 March 2020 at 1430 hours/1500 hours" — NUST publishes the receiving
	// and opening times in one cell.
	hoursSplitRe = regexp.MustCompile(`(?i)(\d{3,4})\s*(?:hours|hrs)?\s*/\s*(\d{3,4})\s*(?:hours|hrs)?`)
	atRe         = regexp.MustCompile(`(?i)\s+at\s+`)
	// "28 December, 2026 (Monday)" — the weekday sometimes trails in brackets
	// instead of leading the string.
	parenSuffixRe = regexp.MustCompile(`\s*\([^)]*\)\s*$`)
	datePortionRe = regexp.MustCompile(`(?i)(\d{1,2}\s+[A-Za-z]+\s+\d{4})`)
)

// ParseDate parses one date string. It returns PrecisionUnknown with a nil
// error when nothing matches, so callers can store the record unpublished and
// queue a review rather than fabricating a value.
func ParseDate(raw string) ParsedDate {
	cleaned := cleanDateString(raw)
	if cleaned == "" {
		return ParsedDate{Precision: PrecisionUnknown, Raw: raw}
	}

	// Try the string as-is, then with a leading weekday ("Monday, 15 Dec 2026").
	candidates := []string{cleaned}
	if idx := strings.Index(cleaned, ", "); idx > 0 && idx < 12 {
		candidates = append(candidates, cleaned[idx+2:])
	}

	for _, cand := range candidates {
		for _, l := range dateLayouts {
			if t, err := time.ParseInLocation(l.layout, cand, PKT); err == nil {
				return ParsedDate{Time: t.UTC(), Precision: l.precision, Raw: raw}
			}
		}
	}
	return ParsedDate{Precision: PrecisionUnknown, Raw: raw}
}

// ParseDateRange handles sources that publish an advertised window in one cell
// ("16/12/2026 - 21/12/2026", NUST). It returns publication and closing.
func ParseDateRange(raw string) (from, to ParsedDate) {
	parts := splitRange(raw)
	if len(parts) != 2 {
		return ParsedDate{Precision: PrecisionUnknown, Raw: raw}, ParsedDate{Precision: PrecisionUnknown, Raw: raw}
	}
	return ParseDate(parts[0]), ParseDate(parts[1])
}

var rangeSeps = []string{" - ", " – ", " to ", " till ", " until ", "—"}

func splitRange(raw string) []string {
	s := cleanDateString(raw)
	for _, sep := range rangeSeps {
		if i := strings.Index(s, sep); i > 0 {
			return []string{strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+len(sep):])}
		}
	}
	return nil
}

// cleanDateString removes the noise that breaks layout parsing: ordinals,
// "hrs"/"PKT" suffixes, weekday prefixes, duplicated spaces and stray commas.
func cleanDateString(raw string) string {
	s := parenSuffixRe.ReplaceAllString(raw, "")
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = spaceRe.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	s = ordinalRe.ReplaceAllString(s, "$1")
	// Urdu notices write the date in Urdu script; map it before parsing so
	// "20 دسمبر 2026" and "۲۰ دسمبر ۲۰۲۶" work like their English forms.
	s = urduToASCII(s)
	// Go's layouts are case-sensitive for AM/PM, and Pakistani portals write
	// "pm", "Pm" and "p.m." interchangeably.
	s = ampmRe.ReplaceAllStringFunc(s, strings.ToUpper)
	s = strings.ReplaceAll(s, "P.M.", "PM")
	s = strings.ReplaceAll(s, "A.M.", "AM")
	s = timeSuffix.ReplaceAllString(s, "")
	// NOTE: do not strip " at " here — "03-10-2026 at 11:30AM" needs it. The
	// 24-hour "at 1430 hours" form gets its own layout below.
	s = hoursSplitRe.ReplaceAllString(s, "$1")
	// Normalise "11:00 AM" variants that use dots (11.00 AM)
	s = strings.ReplaceAll(s, ".00 ", ":00 ")
	return strings.Trim(s, " ,;")
}

// FormatPKT renders a time the way the UI shows it.
func FormatPKT(t time.Time) string {
	return t.In(PKT).Format("02 Jan 2006, 15:04") + " PKT"
}

// ClosingPrecision decides how the UI may render a closing date. A date-only
// value must never be shown with a countdown to the hour.
func ClosingPrecision(p ParsedDate) Precision {
	if p.Precision == "" {
		return PrecisionUnknown
	}
	return p.Precision
}

// MustParse is a test helper: it fails loudly instead of silently returning a
// zero time.
func MustParse(layout, value string) (time.Time, error) {
	t, err := time.ParseInLocation(layout, value, PKT)
	if err != nil {
		return time.Time{}, fmt.Errorf("MustParse(%q): %w", value, err)
	}
	return t.UTC(), nil
}

// ParseClosingOpening handles the one-cell form
// "18 March 2020 at 1430 hours/1500 hours": bid receiving closes at 14:30 and
// bids are opened at 15:00 the same day.
func ParseClosingOpening(raw string) (closing, opening ParsedDate) {
	cleaned := cleanDateString(raw)
	// Look at the un-split text for the two times.
	m := hoursSplitRe.FindStringSubmatch(raw)
	if m == nil {
		return ParseDate(raw), ParsedDate{Precision: PrecisionUnknown, Raw: raw}
	}
	// The date part must be read from the raw string: cleanDateString() has
	// already collapsed the two times into one by then.
	dm := datePortionRe.FindStringSubmatch(raw)
	if dm == nil {
		return ParseDate(raw), ParsedDate{Precision: PrecisionUnknown, Raw: raw}
	}
	datePart := strings.TrimSpace(dm[1])
	_ = cleaned
	closing = ParseDate(datePart + " " + m[1])
	if closing.Precision == PrecisionUnknown {
		return closing, ParsedDate{Precision: PrecisionUnknown, Raw: raw}
	}
	opening = ParseDate(datePart + " " + m[2])
	return closing, opening
}

// urduMonths lets a notice written entirely in Urdu still yield a date.
var urduMonths = strings.NewReplacer(
	"جنوری", "January",
	"فروری", "February",
	"مارچ", "March",
	"اپریل", "April",
	"مئی", "May",
	"جون", "June",
	"جولائی", "July",
	"اگست", "August",
	"ستمبر", "September",
	"اکتوبر", "October",
	"نومبر", "November",
	"دسمبر", "December",
	"جن", "Jan",
	"فر", "Feb",
)

var urduDigits = strings.NewReplacer(
	"۰", "0", "۱", "1", "۲", "2", "۳", "3", "۴", "4",
	"۵", "5", "۶", "6", "۷", "7", "۸", "8", "۹", "9",
)

func urduToASCII(s string) string {
	return urduMonths.Replace(urduDigits.Replace(s))
}
