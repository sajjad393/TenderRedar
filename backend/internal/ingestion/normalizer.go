package ingestion

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tenderradar/backend/internal/sources"
)

// Status mirrors the tender_status enum.
type Status string

const (
	StatusUpcoming    Status = "upcoming"
	StatusOpen        Status = "open"
	StatusClosingSoon Status = "closing_soon"
	StatusClosed      Status = "closed"
	StatusCancelled   Status = "cancelled"
	StatusAwarded     Status = "awarded"
	StatusRetendered  Status = "retendered"
	StatusUnknown     Status = "unknown"
)

// StatusEvidence mirrors status_evidence.
type StatusEvidence string

const (
	EvidenceSourceExplicit StatusEvidence = "source_explicit"
	EvidenceInferred       StatusEvidence = "inferred_from_deadline"
	EvidenceManual         StatusEvidence = "manual_override"
)

// ClosingSoonWindow is the highlight window used by "closing soon" badges.
const ClosingSoonWindow = 72 * time.Hour

// Organization is the pre-resolved issuer. Resolution happens in the
// dedup/identity step so the normaliser stays a pure function.
type Organization struct {
	ID   string
	Slug string
	City string // hq_city: Islamabad | Rawalpindi | Other
}

// Tender is the normalised, canonical record ready for upsert into `tenders`.
type Tender struct {
	SourceCode string
	ExternalID string
	SourceURL  string

	Title            string
	ReferenceNumber  string
	NormalizedRef    string
	OrganizationID   string
	OrganizationCity string
	IssuingOffice    string
	NoticeType       NoticeType
	ProcurementType  string
	TenderNature     string
	Description      string
	ProjectLocation  string

	PublicationDate      *time.Time
	PublicationPrecision Precision
	ClosingDate          *time.Time
	ClosingPrecision     Precision
	BidOpeningDate       *time.Time
	ClosingTimezone      string

	EstimatedValue *string // decimal as text; nil when absent, never 0
	BidSecurityRaw string

	Status         Status
	StatusEvidence StatusEvidence

	InScope     bool
	ContentHash string

	FetchedAt time.Time
}

// Warnings collects non-fatal data problems so QA can count them per source
// instead of the pipeline silently swallowing them.
type Warnings []string

// Normalize maps one RawTender to the canonical shape. It never fabricates a
// value: a missing or unparseable date becomes nil + unknown precision, which
// keeps the record out of deadline-sorted views until reviewed.
func Normalize(raw sources.RawTender, org Organization, now time.Time) (*Tender, Warnings) {
	var warns Warnings

	title := cleanText(raw.Title)
	if title == "" {
		warns = append(warns, "empty title")
	}

	notice := Classify(raw.Title, raw.NoticeTypeRaw)

	t := &Tender{
		SourceCode:       raw.SourceCode,
		ExternalID:       raw.ExternalID,
		SourceURL:        raw.SourceURL,
		Title:            title,
		ReferenceNumber:  cleanText(raw.ReferenceNumber),
		NormalizedRef:    NormalizeReference(raw.ReferenceNumber),
		OrganizationID:   org.ID,
		OrganizationCity: org.City,
		IssuingOffice:    cleanText(raw.IssuingOfficeRaw),
		NoticeType:       notice,
		ProcurementType:  MapProcurementType(raw.ProcurementType, raw.CategoryRaw, title),
		TenderNature:     cleanText(raw.TenderNature),
		Description:      cleanText(raw.Description),
		ProjectLocation:  cleanText(raw.ProjectLocation),
		ClosingTimezone:  "Asia/Karachi",
		BidSecurityRaw:   cleanText(raw.BidSecurityRaw),
		FetchedAt:        raw.FetchedAt,
		InScope:          InScope(org.City, raw.ProjectLocation),
	}

	pub := ParseDate(raw.PublishedRaw)
	closeP := ParseDate(raw.ClosingRaw)
	openP := ParseDate(raw.BidOpeningRaw)

	// A source that publishes a range in one cell ("16/12/2026 - 21/12/2026")
	// gives us both ends.
	if closeP.Precision == PrecisionUnknown {
		if from, to := ParseDateRange(raw.ClosingRaw); to.Precision != PrecisionUnknown {
			if pub.Precision == PrecisionUnknown {
				pub = from
			}
			closeP = to
		}
	}

	if pub.Precision == PrecisionUnknown {
		if raw.PublishedRaw != "" {
			warns = append(warns, fmt.Sprintf("unparseable publication date %q", raw.PublishedRaw))
		}
	} else {
		tt := pub.Time
		t.PublicationDate = &tt
	}
	t.PublicationPrecision = pub.Precision

	if closeP.Precision == PrecisionUnknown {
		if raw.ClosingRaw != "" {
			warns = append(warns, fmt.Sprintf("unparseable closing date %q", raw.ClosingRaw))
		}
	} else {
		tt := closeP.Time
		t.ClosingDate = &tt
	}
	t.ClosingPrecision = closeP.Precision

	if openP.Precision != PrecisionUnknown {
		tt := openP.Time
		t.BidOpeningDate = &tt
	}

	if v, ok := parseMoney(raw.EstimatedValue); ok {
		t.EstimatedValue = &v
	} else if strings.TrimSpace(raw.EstimatedValue) != "" {
		warns = append(warns, fmt.Sprintf("unparseable estimated value %q", raw.EstimatedValue))
	}

	// Chronology checks: a closing date before its publication date is a data
	// error, not a real tender.
	if t.PublicationDate != nil && t.ClosingDate != nil && t.ClosingDate.Before(*t.PublicationDate) {
		warns = append(warns, "closing date precedes publication date")
	}

	t.Status, t.StatusEvidence = InferStatus(now, t.PublicationDate, t.ClosingDate, notice, raw.StatusRaw)
	t.ContentHash = ContentHash(t)

	return t, warns
}

// InferStatus implements the state machine from spec §5.3. Source-explicit
// statements always win; everything else is derived from the deadline.
func InferStatus(now time.Time, pub, closing *time.Time, notice NoticeType, statusRaw string) (Status, StatusEvidence) {
	if s, ok := explicitStatus(statusRaw); ok {
		return s, EvidenceSourceExplicit
	}
	// A cancellation notice cancels its parent even without the word in a
	// status column.
	if notice == NoticeCancellation {
		return StatusCancelled, EvidenceInferred
	}
	if pub != nil && pub.After(now) {
		return StatusUpcoming, EvidenceInferred
	}
	if closing == nil {
		return StatusUnknown, EvidenceInferred
	}
	switch {
	case closing.Before(now):
		return StatusClosed, EvidenceInferred
	case closing.Sub(now) <= ClosingSoonWindow:
		return StatusClosingSoon, EvidenceInferred
	default:
		return StatusOpen, EvidenceInferred
	}
}

var explicitStatuses = []struct {
	status Status
	words  []string
}{
	{StatusCancelled, []string{"cancelled", "canceled", "cancel", "annulled", "منسوخ"}},
	{StatusAwarded, []string{"awarded", "award", "contract awarded", "l1", "opened and awarded"}},
	{StatusRetendered, []string{"retendered", "re-tendered", "re-invited"}},
	{StatusClosed, []string{"closed", "bid closed", "expired", "deadline over"}},
}

func explicitStatus(raw string) (Status, bool) {
	s := normaliseForMatch(raw)
	if s == "" {
		return "", false
	}
	for _, e := range explicitStatuses {
		for _, w := range e.words {
			if hasWord(s, w) || strings.Contains(s, w) {
				return e.status, true
			}
		}
	}
	return "", false
}

// MapProcurementType maps source vocabulary onto our enum. Category keywords
// are a last resort; "unknown" is an honest answer.
func MapProcurementType(procurementRaw, categoryRaw, title string) string {
	hay := normaliseForMatch(procurementRaw + " " + categoryRaw + " " + title)
	switch {
	case containsAny(hay, "consultancy", "consultant", "advisory", "technical assistance", "مشاورت"):
		return "consultancy"
	case containsAny(hay, "works", "construction", "civil", "repair", "renovation", "road", "building", "تعمیرات"):
		return "works"
	case containsAny(hay, "goods", "supply", "procurement of", "purchase", "equipment", "machinery", "furniture", "خریداری"):
		return "goods"
	case containsAny(hay, "services", "hiring of", "maintenance contract", "outsourcing", "خدمات"):
		return "services"
	case containsAny(hay, "non-consultancy", "non consultancy"):
		return "non_consultancy"
	}
	return "unknown"
}

func containsAny(hay string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(hay, n) {
			return true
		}
	}
	return false
}

// InScope implements the V1 geography rule: the issuing organisation must be
// headquartered in Islamabad or Rawalpindi. project_location is never used to
// exclude a tender — a federal body in Islamabad may run a project in Gilgit.
func InScope(orgCity, projectLocation string) bool {
	_ = projectLocation // deliberately unused; documented above
	switch orgCity {
	case "Islamabad", "Rawalpindi":
		return true
	default:
		return false
	}
}

// NormalizeReference canonicalises reference numbers for dedup tier 2.
//
// It must produce byte-identical output to the SQL function
// normalize_reference() in migration 0001 (regexp_replace(upper(txt),
// '[^A-Z0-9]', ”, 'g')), because the trigger on `tenders` overwrites whatever
// we send and the tier-2 lookup compares against the stored value. Keeping
// separators here was a real bug: Go produced "NUST-TESTQ-2026-77" while the
// database held "NUSTTESTQ202677", so no cross-portal duplicate ever matched.
func NormalizeReference(raw string) string {
	s := strings.ToUpper(cleanText(raw))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ContentHash fingerprints the fields that matter for change detection, so the
// re-check job only writes a new version when something actually changed.
func ContentHash(t *Tender) string {
	var b strings.Builder
	write := func(parts ...string) {
		for _, p := range parts {
			b.WriteString(p)
			b.WriteByte('\x1f')
		}
	}
	write(t.Title, t.ReferenceNumber, t.OrganizationID, string(t.NoticeType),
		t.ProcurementType, t.Description, t.ProjectLocation)
	write(fmtTime(t.PublicationDate), fmtTime(t.ClosingDate), fmtTime(t.BidOpeningDate))
	if t.EstimatedValue != nil {
		write(*t.EstimatedValue)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// parseMoney pulls a number out of "Rs. 1,250,000/-", "PKR 25.5 million" and
// "12,00,000". Returns the decimal text and whether anything was found.
func parseMoney(raw string) (string, bool) {
	s := cleanText(raw)
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	multiplier := 1.0
	switch {
	case strings.Contains(lower, "billion") || strings.Contains(lower, "ارب"):
		multiplier = 1_000_000_000
	case strings.Contains(lower, "million") || strings.Contains(lower, "ملین"):
		multiplier = 1_000_000
	case strings.Contains(lower, "lakh") || strings.Contains(lower, "lac") || strings.Contains(lower, "لاکھ"):
		multiplier = 100_000
	}

	// Stop the multiplier word from being read as a digit run.
	for _, w := range []string{"billion", "million", "lakh", "lacs", "lac"} {
		lower = strings.ReplaceAll(lower, w, "")
	}

	// Read the first digit run, allowing thousands separators and one decimal
	// point inside it: "1,250,000.50" -> "1250000.50", "Rs 5,000/-(approx)" -> "5000".
	var digits strings.Builder
	seenDigit, seenDot, finished := false, false, false
	for _, r := range lower {
		if finished {
			break
		}
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
			seenDigit = true
		case r == ',' && seenDigit:
			continue
		case r == '.' && seenDigit && !seenDot:
			digits.WriteRune(r)
			seenDot = true
		case seenDigit:
			finished = true
		}
	}
	num := digits.String()
	if num == "" || num == "." {
		return "", false
	}
	var f float64
	if _, err := fmt.Sscanf(num, "%f", &f); err != nil || f <= 0 {
		return "", false
	}
	return fmt.Sprintf("%.2f", f*multiplier), true
}

// cleanText collapses whitespace and removes the zero-width and RTL artefacts
// that Urdu pages inject into otherwise plain ASCII fields.
func cleanText(s string) string {
	s = strings.NewReplacer(
		"\u200b", "", "\u200e", "", "\u200f", "", "\ufeff", "",
		"\u00a0", " ", "\r", " ", "\n", " ", "\t", " ",
	).Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

// slug registry: per-run cache of title→slug, guarded because the worker
// normalises records concurrently.
var (
	slugMu    sync.Mutex
	slugCache = map[string]string{}
)

// Slugify makes a URL-safe slug that keeps Urdu titles readable in the URL by
// falling back to a stable hash when the title has no Latin characters.
func Slugify(title, publicCode string) string {
	slugMu.Lock()
	key := title + "|" + publicCode
	if v, ok := slugCache[key]; ok {
		slugMu.Unlock()
		return v
	}
	slugMu.Unlock()

	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r == ' ' || r == '-' || r == '/' || r == '&' || r == ',':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 70 {
		slug = strings.Trim(slug[:70], "-")
	}
	if slug == "" || publicCode != "" {
		// Always suffix with the public code so two offices publishing the same
		// generic title ("Notice Inviting Tender") never collide.
		if publicCode != "" {
			if slug == "" {
				slug = strings.ToLower(publicCode)
			} else {
				slug = slug + "-" + strings.ToLower(publicCode)
			}
		}
	}
	if slug == "" {
		sum := sha256.Sum256([]byte(title))
		slug = "tender-" + hex.EncodeToString(sum[:4])
	}

	slugMu.Lock()
	slugCache[key] = slug
	slugMu.Unlock()
	return slug
}
