// Package ingestion turns raw connector output into canonical records:
// classification, date normalisation, status inference and the V1 scope gate.
package ingestion

import "strings"

// NoticeType mirrors the notice_type enum in PostgreSQL.
type NoticeType string

const (
	NoticeTender           NoticeType = "tender"
	NoticeIFB              NoticeType = "ifb"
	NoticeRFP              NoticeType = "rfp"
	NoticePrequalification NoticeType = "prequalification"
	NoticeEOI              NoticeType = "eoi"
	NoticeCorrigendum      NoticeType = "corrigendum"
	NoticeExtension        NoticeType = "extension"
	NoticeCancellation     NoticeType = "cancellation"
	NoticeRetender         NoticeType = "retender"
	NoticeAuction          NoticeType = "auction"
	NoticeJob              NoticeType = "job"
	NoticeAnnouncement     NoticeType = "announcement"
	NoticeOther            NoticeType = "other"
)

// excludedTypes must never appear in the public directory (spec §5.1).
var excludedTypes = map[NoticeType]bool{
	NoticeAuction: true,
	NoticeJob:     true,
	NoticeOther:   true,
}

// IsExcluded reports whether a notice type is filtered out of the directory.
func IsExcluded(t NoticeType) bool { return excludedTypes[t] }

// rule is one deterministic keyword rule. Rules are ordered: the first match
// wins, and exclusions come first so a borderline auction is never published
// just because its title also contains the word "tender".
type rule struct {
	notice   NoticeType
	keywords []string
	// all requires every keyword to be present (for compound rules like
	// "corrigendum" + "cancel").
	all bool
}

var rules = []rule{
	// ---- exclusions first: fail closed ----
	{notice: NoticeAuction, keywords: []string{
		"auction", "open auction", "disposal of", "scrap sale", "niilam",
		"نیلام", "نیلامی", "فروخت", "رضاکارانہ فروخت",
	}},
	{notice: NoticeJob, keywords: []string{
		"situation vacant", "careers", "career opportunity", "career opportunities",
		"walk-in interview",
		"job opportunity", "jobs", "appointment of", "recruitment",
		"آسامیاں", "آسامی", "بھرتی", "نوکری",
	}},

	// ---- amendments: cancellation outranks corrigendum ----
	{notice: NoticeCancellation, keywords: []string{
		"cancellation", "cancelled", "canceled", "annulled", "withdrawn", "withdrawal",
		"منسوخ", "منسوخی",
	}},
	{notice: NoticeCancellation, keywords: []string{"corrigendum", "cancel"}, all: true},
	{notice: NoticeCancellation, keywords: []string{"tender", "cancel"}, all: true},

	{notice: NoticeExtension, keywords: []string{
		"date extension", "deadline extended", "extension in closing",
		"closing date extended", "extended upto", "extended until",
		// Bid-side phrasings: "Extension in Bid Submission Deadline",
		// "Date of Bid Opening Extended".
		"extension in bid", "extension of bid", "extension in deadline",
		"bid submission deadline", "bid opening extended", "opening extended",
		"تاریخ میں توسیع", "توسیع",
	}},
	{notice: NoticeRetender, keywords: []string{
		"re-tender", "retender", "re-invited", "2nd time", "second time",
		"دوبارہ", "دوبارہ ٹینڈر",
	}},
	{notice: NoticeCorrigendum, keywords: []string{
		"corrigendum", "addendum", "amendment", "errata", "corrigenda",
		"اصلاح", "ترمیم",
	}},
	{notice: NoticePrequalification, keywords: []string{
		"pre-qualification", "prequalification", "pre qualification",
	}},
	{notice: NoticeEOI, keywords: []string{
		"expression of interest",
	}},
	{notice: NoticeRFP, keywords: []string{
		"request for proposal",
	}},
}

// Classify determines the notice type from the title plus whatever type label
// the source itself supplied. Deterministic by design: an ML classifier can
// replace this later behind the same signature, but every rule here is
// auditable and testable.
func Classify(title, sourceTypeRaw string) NoticeType {
	text := " " + normaliseForMatch(title) + " " + normaliseForMatch(sourceTypeRaw) + " "

	for _, r := range rules {
		if r.all {
			matched := true
			for _, kw := range r.keywords {
				if !strings.Contains(text, " "+normaliseForMatch(kw)+" ") && !strings.Contains(text, normaliseForMatch(kw)) {
					matched = false
					break
				}
			}
			if matched {
				return r.notice
			}
			continue
		}
		for _, kw := range r.keywords {
			if strings.Contains(text, normaliseForMatch(kw)) {
				return r.notice
			}
		}
	}

	// Abbreviations need word boundaries: "rfp" inside "purrfpr" is not an RFP.
	if hasWord(text, "rfp") {
		return NoticeRFP
	}
	if hasWord(text, "eoi") {
		return NoticeEOI
	}
	if hasWord(text, "ifb") || hasWord(text, "invitation for bid") {
		return NoticeIFB
	}
	return NoticeTender
}

// hasWord matches a token surrounded by non-letters.
func hasWord(text, word string) bool {
	idx := 0
	for {
		i := strings.Index(text[idx:], word)
		if i < 0 {
			return false
		}
		start := idx + i
		end := start + len(word)
		beforeOK := start == 0 || !isLetter(text[start-1])
		afterOK := end >= len(text) || !isLetter(text[end])
		if beforeOK && afterOK {
			return true
		}
		idx = end
	}
}

func isLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// normaliseForMatch lowercases, collapses whitespace and normalises dashes so
// "Re-Tender" and "re  tender" behave the same.
func normaliseForMatch(s string) string {
	s = strings.ToLower(s)
	replacer := strings.NewReplacer("–", "-", "—", "-", "\u00a0", " ", "\t", " ", "\n", " ")
	s = replacer.Replace(s)
	return strings.Join(strings.Fields(s), " ")
}
