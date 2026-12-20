package ingestion

import (
	"regexp"
	"strings"
	"time"
)

// DeadlineCandidate is a closing date recovered from prose — usually the body
// of a notice PDF. The zero value means "nothing found".
type DeadlineCandidate struct {
	Date       ParsedDate
	Phrase     string  // the keyword that matched, e.g. "Last date for submission"
	Evidence   string  // the line the date was read from
	Confidence float64 // 0..1
}

// deadlinePhrases are the wordings that actually appear on Pakistani notices.
// They are deliberately specific: "date" alone appears next to publication
// dates, and confusing the two would corrupt the QA deadline metric.
var deadlinePhrases = []struct {
	phrase string
	weight float64
}{
	{"last date for submission", 1.0},
	{"last date of submission", 1.0},
	{"last date for receipt", 0.95},
	{"last date for submission of bids", 1.0},
	{"bid submission deadline", 0.95},
	{"deadline for submission", 0.95},
	{"closing date & time", 0.95},
	{"closing date and time", 0.95},
	{"closing date/time", 0.95},
	{"date of closing", 0.9},
	{"closing date", 0.9},
	{"submission deadline", 0.9},
	{"due date", 0.8},
	{"must be received by", 0.8},
	{"on or before", 0.7},
	{"آخری تاریخ", 0.95},
	{"تاریخ اختتام", 0.9},
}

// deadlineLineNoise marks lines that mention deadlines in order to *exclude*
// them ("no extension in closing date has been granted").
var deadlineLineNoise = []string{
	"extension in closing date", "no extension", "extended", "cancelled",
	"postpon", "earlier", "previous", "old date", "was", "instead of",
}

var multiSpace = regexp.MustCompile("[ \\t\\x{00a0}]+")

// ExtractDeadline finds the most credible closing date in a block of text.
//
// It is intentionally conservative: returning nothing is a valid, useful
// answer (the record stays out of deadline-sorted views and lands in the
// review queue), whereas a wrong date silently breaks the site's only promise.
func ExtractDeadline(text string) DeadlineCandidate {
	lines := splitLines(text)
	best := DeadlineCandidate{Date: ParsedDate{Precision: PrecisionUnknown}}

	for i, line := range lines {
		lower := strings.ToLower(line)
		for _, p := range deadlinePhrases {
			if !strings.Contains(lower, p.phrase) {
				continue
			}
			if isDeadlineNoise(lower) {
				continue
			}

			// Look for the date on the same line first, then on the next two
			// lines — notices are often laid out as a label stacked over a value.
			candidates := []struct {
				text string
				conf float64
			}{
				{afterPhrase(line, p.phrase), p.weight},
				{line, p.weight * 0.97},
			}
			for k := 1; k <= 2 && i+k < len(lines); k++ {
				candidates = append(candidates, struct {
					text string
					conf float64
				}{lines[i+k], p.weight * (0.9 - 0.08*float64(k))})
			}

			for _, c := range candidates {
				parsed := parseFirstDate(c.text)
				if parsed.Precision == PrecisionUnknown {
					continue
				}
				if parsed.Time.Before(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)) {
					continue
				}
				if parsed.Precision == PrecisionDateOnly {
					c.conf -= 0.05 // a date without a time is weaker evidence
				}
				if c.conf > best.Confidence {
					best = DeadlineCandidate{
						Date:       parsed,
						Phrase:     p.phrase,
						Evidence:   strings.TrimSpace(line),
						Confidence: clamp01(c.conf),
					}
				}
			}
		}
	}
	return best
}

func splitLines(text string) []string {
	repl := strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u00a0", " ")
	raw := strings.Split(repl.Replace(text), "\n")
	out := make([]string, 0, len(raw))
	for _, l := range raw {
		l = strings.TrimSpace(multiSpace.ReplaceAllString(l, " "))
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func isDeadlineNoise(lower string) bool {
	for _, n := range deadlineLineNoise {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// afterPhrase returns the part of the line that follows the keyword, so
// "Closing Date: 18/12/2026 11:00 AM" is parsed from "18/12/2026 11:00 AM".
func afterPhrase(line, phrase string) string {
	idx := strings.Index(strings.ToLower(line), phrase)
	if idx < 0 {
		return line
	}
	tail := strings.TrimSpace(line[idx+len(phrase):])
	tail = strings.TrimLeft(tail, " :-–—.=,\t")
	if tail == "" {
		return line
	}
	if len(tail) > 80 {
		tail = tail[:80]
	}
	return tail
}

// parseFirstDate tries the whole fragment, then progressively shorter cuts, so
// trailing words ("(Wednesday) at CDA headquarters") do not defeat the parser.
func parseFirstDate(fragment string) ParsedDate {
	// Urdu notices wrap the date in Urdu words; map the script first so the
	// date parser only ever sees ASCII.
	fragment = strings.TrimSpace(urduToASCII(fragment))
	if fragment == "" {
		return ParsedDate{Precision: PrecisionUnknown}
	}
	if d := ParseDate(fragment); d.Precision != PrecisionUnknown {
		return d
	}
	words := strings.Fields(fragment)
	// Drop trailing words, then leading words: labels and prose both surround
	// the value ("... submission deadline is 20 December 2026 at 1100 hours").
	for take := len(words) - 1; take >= 3; take-- {
		if d := ParseDate(strings.Join(words[:take], " ")); d.Precision != PrecisionUnknown {
			return d
		}
	}
	for skip := 1; skip+3 <= len(words); skip++ {
		if d := ParseDate(strings.Join(words[skip:], " ")); d.Precision != PrecisionUnknown {
			return d
		}
	}
	for take := len(words) - 1; take >= 3; take-- {
		for skip := 1; skip < len(words)-take; skip++ {
			if d := ParseDate(strings.Join(words[skip:skip+take], " ")); d.Precision != PrecisionUnknown {
				return d
			}
		}
	}
	// Last resort: scan whole-date-shaped substrings.
	for _, m := range dateShapedRe.FindAllString(fragment, -1) {
		if d := ParseDate(m); d.Precision != PrecisionUnknown {
			return d
		}
	}
	return ParsedDate{Precision: PrecisionUnknown}
}

var dateShapedRe = regexp.MustCompile(
	`(?i)(\d{1,2}[/-]\d{1,2}[/-]\d{2,4}(\s+at\s+\d{1,2}[:.]\d{2}\s*[ap]\.?m?\.?)?` +
		`|\d{1,2}\s+[A-Za-z]{3,9},?\s+\d{4}(\s+(at\s+)?\d{3,4}(\s*hours)?)?` +
		`|[A-Za-z]{3,9}\s+\d{1,2},?\s+\d{4}(\s+\d{1,2}:\d{2}\s*[AP]M)?` +
		`|\d{4}-\d{2}-\d{2})`)

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
