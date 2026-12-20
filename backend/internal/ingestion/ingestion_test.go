package ingestion

import (
	"strings"
	"testing"
	"time"

	"github.com/tenderradar/backend/internal/sources"
)

func TestParseDateRealWorldFormats(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantUTC string // "" means unknown
		wantPre Precision
	}{
		{"epms full month pm", "Jan 25, 2027 11:00 AM", "2027-01-25T06:00:00Z", PrecisionExact},
		{"epms pm lowercase", "Jan 5, 2027 3:30 pm", "2027-01-05T10:30:00Z", PrecisionExact},
		{"cda comma", "15 Dec, 2026", "2026-12-14T19:00:00Z", PrecisionDateOnly},
		{"day month year", "15 December 2026", "2026-12-14T19:00:00Z", PrecisionDateOnly},
		{"pims at-time", "03-10-2026 at 11:30AM", "2026-10-03T06:30:00Z", PrecisionExact},
		{"nust dmy slash", "16/12/2026", "2026-12-15T19:00:00Z", PrecisionDateOnly},
		{"iso datetime", "2027-01-25 16:45:00", "2027-01-25T11:45:00Z", PrecisionExact},
		{"ordinal suffix", "25th January 2027", "2027-01-24T19:00:00Z", PrecisionDateOnly},
		{"hrs suffix", "25 Jan 2027 1100 hrs", "2027-01-25T06:00:00Z", PrecisionExact},
		{"pkt suffix", "25 January 2027 11:00 AM PKT", "2027-01-25T06:00:00Z", PrecisionExact},
		{"weekday prefix", "Monday, 15 Dec 2026", "2026-12-14T19:00:00Z", PrecisionDateOnly},
		{"garbage", "as per schedule", "", PrecisionUnknown},
		{"empty", "", "", PrecisionUnknown},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ParseDate(c.raw)
			if got.Precision != c.wantPre {
				t.Fatalf("precision = %q, want %q", got.Precision, c.wantPre)
			}
			if c.wantUTC == "" {
				if !got.Time.IsZero() {
					t.Fatalf("expected zero time, got %v", got.Time)
				}
				return
			}
			if got.Time.Format(time.RFC3339) != c.wantUTC {
				t.Fatalf("time = %s, want %s (PKT->UTC conversion)",
					got.Time.Format(time.RFC3339), c.wantUTC)
			}
		})
	}
}

func TestParseDateRange(t *testing.T) {
	from, to := ParseDateRange("16/12/2026 - 21/12/2026")
	if from.Time.In(PKT).Format("2006-01-02") != "2026-12-16" || to.Time.In(PKT).Format("2006-01-02") != "2026-12-21" {
		t.Fatalf("range = %v .. %v", from.Time, to.Time)
	}
	if _, to := ParseDateRange("sometime next month"); to.Precision != PrecisionUnknown {
		t.Fatalf("expected unknown precision for prose")
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		title string
		raw   string
		want  NoticeType
	}{
		{"Supply of Office Furniture", "", NoticeTender},
		{"Tender for Construction of Boundary Wall", "works", NoticeTender},
		{"CORRIGENDUM NO. 2 - Supply of Vehicles", "", NoticeCorrigendum},
		{"Corrigendum: Tender Cancelled", "", NoticeCancellation},
		{"Date Extension Notice - Provision of Security Services", "", NoticeExtension},
		{"Re-Tender for Janitorial Services", "", NoticeRetender},
		{"Expression of Interest for Transaction Advisory", "", NoticeEOI},
		{"Request for Proposal - Feasibility Study", "", NoticeRFP},
		{"Pre-Qualification of Contractors for 220kV Grid", "", NoticePrequalification},
		{"Open Auction of Surplus Vehicles", "", NoticeAuction},
		{"Situation Vacant - Deputy Director (BPS-18)", "", NoticeJob},
		{"Walk-in Interview for Consultant", "", NoticeJob},
		{"Invitation for Bids (IFB) - Solarization", "", NoticeIFB},
		{"RFP for IT Audit", "", NoticeRFP},
		{"Tender for printing of registers", "", NoticeTender},
		{"نیلام برائے گاڑیاں", "", NoticeAuction},
		{"آسامی خالی ہے", "", NoticeJob},
		{"تعمیراتی کام کے لیے ٹینڈر", "", NoticeTender},
		{"Tender for disposal of scrap", "", NoticeAuction},
		{"Amendment in Technical Specifications", "", NoticeCorrigendum},

		// --- second batch: wording taken from real federal/provincial notices ---
		{"Notice Inviting Tender for Repair of Roads in Sector I-8", "", NoticeTender},
		{"Procurement of Stationery Items for Financial Year 2026-27", "", NoticeTender},
		{"Supply, Installation and Commissioning of 30 kW Solar System", "", NoticeTender},
		{"Provision of Janitorial Services at CDA Headquarters", "", NoticeTender},
		{"Hiring of Consultancy Services for Structural Design", "", NoticeTender},
		{"Citizen Feedback Survey - Request for Proposal", "", NoticeRFP},
		{"Expression of Interest (EOI) for Outsourcing of Parking", "", NoticeEOI},
		{"Pre-Qualification of Firms for Civil Works", "", NoticePrequalification},
		{"Corrigendum No 1 for Tender No 45", "", NoticeCorrigendum},
		{"Tender Cancellation Notice - Supply of LNG", "", NoticeCancellation},
		{"Withdrawal of Tender for Security Services", "", NoticeCancellation},
		{"Extension in Bid Submission Deadline", "", NoticeExtension},
		{"Date of Bid Opening Extended", "", NoticeExtension},
		{"Second Time Invitation for Supply of Medicines", "", NoticeRetender},
		{"Auction of obsolete machinery and scrap", "", NoticeAuction},
		{"Recruitment of Assistant Engineers", "", NoticeJob},
		{"Career Opportunities - Manager Finance", "", NoticeJob},
		{"مشترکہ منصوبے کی تعمیر کے لیے ٹینڈر", "", NoticeTender},
		{"ٹینڈر کی تاریخ میں توسیع", "", NoticeExtension},
		{"نیلامی برائے اسکریپ", "", NoticeAuction},
		{"EOI for hiring transaction advisors", "", NoticeEOI},
		{"IFB for equipment supply", "", NoticeIFB},
		{"Tender for supply of 200 laptops", "  ", NoticeTender},
	}

	var correct int
	for _, c := range cases {
		got := Classify(c.title, c.raw)
		if got == c.want {
			correct++
			continue
		}
		t.Errorf("Classify(%q) = %q, want %q", c.title, got, c.want)
	}
	// Spec §4.2 acceptance: >= 95% on a labelled corpus of >= 40 titles.
	accuracy := float64(correct) / float64(len(cases)) * 100
	if len(cases) < 40 {
		t.Fatalf("corpus has %d titles, the acceptance gate needs >= 40", len(cases))
	}
	if accuracy < 95 {
		t.Fatalf("classifier accuracy %.1f%% (%d/%d), gate is 95%%", accuracy, correct, len(cases))
	}
	t.Logf("classifier accuracy: %.1f%% on %d real-world titles", accuracy, len(cases))
}

func TestExcludedTypesNeverPublishable(t *testing.T) {
	for _, ty := range []NoticeType{NoticeAuction, NoticeJob, NoticeOther} {
		if !IsExcluded(ty) {
			t.Errorf("%s must be excluded from the directory", ty)
		}
	}
	for _, ty := range []NoticeType{NoticeTender, NoticeIFB, NoticeCorrigendum, NoticeExtension, NoticeCancellation} {
		if IsExcluded(ty) {
			t.Errorf("%s must stay publishable", ty)
		}
	}
}

func TestInferStatus(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tp := func(d time.Duration) *time.Time { v := now.Add(d); return &v }

	cases := []struct {
		name   string
		pub    *time.Time
		close  *time.Time
		notice NoticeType
		raw    string
		want   Status
		evid   StatusEvidence
	}{
		{"future publication", tp(48 * time.Hour), tp(240 * time.Hour), NoticeTender, "", StatusUpcoming, EvidenceInferred},
		{"comfortably open", tp(-72 * time.Hour), tp(240 * time.Hour), NoticeTender, "", StatusOpen, EvidenceInferred},
		{"inside 72h window", tp(-72 * time.Hour), tp(48 * time.Hour), NoticeTender, "", StatusClosingSoon, EvidenceInferred},
		{"exactly now closes", tp(-72 * time.Hour), tp(0), NoticeTender, "", StatusClosingSoon, EvidenceInferred},
		{"past deadline", tp(-240 * time.Hour), tp(-time.Hour), NoticeTender, "", StatusClosed, EvidenceInferred},
		{"no deadline at all", tp(-24 * time.Hour), nil, NoticeTender, "", StatusUnknown, EvidenceInferred},
		{"source says cancelled", tp(-24 * time.Hour), tp(240 * time.Hour), NoticeTender, "Cancelled due to budget", StatusCancelled, EvidenceSourceExplicit},
		{"source says awarded", tp(-24 * time.Hour), tp(240 * time.Hour), NoticeTender, "Awarded", StatusAwarded, EvidenceSourceExplicit},
		{"cancellation notice without status column", tp(-24 * time.Hour), tp(240 * time.Hour), NoticeCancellation, "", StatusCancelled, EvidenceInferred},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ev := InferStatus(now, c.pub, c.close, c.notice, c.raw)
			if got != c.want || ev != c.evid {
				t.Fatalf("got %s/%s, want %s/%s", got, ev, c.want, c.evid)
			}
		})
	}
}

func TestInScopeUsesHeadquartersOnly(t *testing.T) {
	if !InScope("Islamabad", "Gilgit") {
		t.Fatal("a federal body in Islamabad must stay in scope even for a Gilgit project")
	}
	if !InScope("Rawalpindi", "") {
		t.Fatal("Rawalpindi HQ must be in scope")
	}
	if InScope("Other", "Islamabad") {
		t.Fatal("project_location must never pull an out-of-scope HQ into the directory")
	}
}

func TestNormalizeReference(t *testing.T) {
	pairs := [][2]string{
		// Must match SQL normalize_reference() byte for byte — separators are
		// stripped, not replaced.
		{"EPMS/2026/1234-A", "EPMS20261234A"},
		{"epms 2026 1234 a", "EPMS20261234A"},
		{"  No. CDA/MP&O/2026/45  ", "NOCDAMPO202645"},
		{"", ""},
	}
	for _, p := range pairs {
		if got := NormalizeReference(p[0]); got != p[1] {
			t.Errorf("NormalizeReference(%q) = %q, want %q", p[0], got, p[1])
		}
	}
}

func TestTitleSimilarity(t *testing.T) {
	high := TitleSimilarity(
		"Supply of Office Furniture for Directorate of Education",
		"Supply of Office Furniture Directorate of Education",
	)
	if high < 0.82 {
		t.Fatalf("near-duplicate titles scored %.2f, want >= 0.82", high)
	}
	low := TitleSimilarity(
		"Supply of Office Furniture",
		"Construction of Boundary Wall at Sector H-9",
	)
	if low > 0.2 {
		t.Fatalf("unrelated titles scored %.2f, want <= 0.2", low)
	}
	// Reference numbers must dominate: same words, different year.
	a := TitleSimilarity("Tender No 45 Supply of Uniforms", "Tender No 46 Supply of Uniforms")
	b := TitleSimilarity("Tender No 45 Supply of Uniforms", "Tender No 45 Supply of Uniforms")
	if a >= b {
		t.Fatalf("differing reference tokens must reduce similarity (%0.2f vs %0.2f)", a, b)
	}
}

func TestSlugifyIncludesPublicCode(t *testing.T) {
	if got := Slugify("Supply of Office Furniture", "TR-000123"); got != "supply-of-office-furniture-tr-000123" {
		t.Fatalf("slug = %q", got)
	}
	// Urdu-only title must still produce a usable slug.
	got := Slugify("نیلام برائے گاڑیاں", "TR-000124")
	if got != "tr-000124" {
		t.Fatalf("urdu slug = %q, want the public code fallback", got)
	}
	long := Slugify(strings.Repeat("verylongword ", 20), "TR-000125")
	if len(long) > 95 {
		t.Fatalf("slug too long: %d chars", len(long))
	}
}

func TestNormalizeFullRecord(t *testing.T) {
	org := Organization{ID: "00000000-0000-0000-0000-000000000001", Slug: "cda", City: "Islamabad"}
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

	raw := sources.RawTender{
		SourceCode:      "cda",
		ExternalID:      "4182",
		SourceURL:       "https://www.cda.gov.pk/tenders/4182",
		Title:           "  Provision of Security Guards  ",
		ReferenceNumber: "CDA/MP&O/2026/45",
		CategoryRaw:     "Services",
		PublishedRaw:    "15 Dec, 2026",
		ClosingRaw:      "21 Dec, 2026",
		EstimatedValue:  "Rs. 1,250,000/-",
		ProjectLocation: "CDA Headquarters, Islamabad",
		FetchedAt:       now,
	}

	tender, warns := Normalize(raw, org, now)
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if tender.Title != "Provision of Security Guards" {
		t.Fatalf("title = %q", tender.Title)
	}
	if tender.ProcurementType != "services" {
		t.Fatalf("procurement type = %q", tender.ProcurementType)
	}
	if tender.EstimatedValue == nil || *tender.EstimatedValue != "1250000.00" {
		t.Fatalf("value = %v", tender.EstimatedValue)
	}
	if tender.Status != StatusClosingSoon {
		t.Fatalf("status = %q, want closing_soon (21 Dec from 19 Dec)", tender.Status)
	}
	if tender.ClosingPrecision != PrecisionDateOnly {
		t.Fatalf("closing precision = %q", tender.ClosingPrecision)
	}
	if !tender.InScope {
		t.Fatal("CDA is Islamabad HQ, must be in scope")
	}
	if tender.ContentHash == "" {
		t.Fatal("content hash missing")
	}

	// Same input -> same hash (idempotent re-fetch writes no new version).
	again, _ := Normalize(raw, org, now)
	if again.ContentHash != tender.ContentHash {
		t.Fatal("content hash is not stable across identical fetches")
	}

	// Changed deadline -> different hash.
	raw.ClosingRaw = "24 Dec, 2026"
	changed, _ := Normalize(raw, org, now)
	if changed.ContentHash == tender.ContentHash {
		t.Fatal("changing the closing date must change the content hash")
	}
}

func TestNormalizeQuarantinesBadDates(t *testing.T) {
	org := Organization{ID: "o", City: "Islamabad"}
	now := time.Now().UTC()
	raw := sources.RawTender{
		Title:          "Tender for X",
		PublishedRaw:   "rolling basis",
		ClosingRaw:     "to be announced",
		EstimatedValue: "as per BOQ",
	}
	tender, warns := Normalize(raw, org, now)
	if tender.PublicationDate != nil || tender.ClosingDate != nil {
		t.Fatal("unparseable dates must stay nil, never invented")
	}
	if tender.PublicationPrecision != PrecisionUnknown || tender.ClosingPrecision != PrecisionUnknown {
		t.Fatal("precision must be unknown when parsing failed")
	}
	if len(warns) != 3 {
		t.Fatalf("want 3 warnings (publication, closing, value), got %d: %v", len(warns), warns)
	}
}

func TestParseMoney(t *testing.T) {
	cases := map[string]string{
		"Rs. 1,250,000/-":         "1250000.00",
		"PKR 25.5 million":        "25500000.00",
		"Rs 12 lakh":              "1200000.00",
		"2.5 billion":             "2500000000.00",
		"About Rs 5,000 (approx)": "5000.00",
	}
	for in, want := range cases {
		got, ok := parseMoney(in)
		if !ok || got != want {
			t.Errorf("parseMoney(%q) = %q/%v, want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "as per BOQ", "N/A", "0"} {
		if _, ok := parseMoney(bad); ok {
			t.Errorf("parseMoney(%q) should have failed", bad)
		}
	}
}

func TestParseClosingOpeningNUST(t *testing.T) {
	closing, opening := ParseClosingOpening("18 March 2020 at 1430 hours/1500 hours")
	if closing.Precision != PrecisionExact {
		t.Fatalf("closing precision = %q", closing.Precision)
	}
	if got := closing.Time.In(PKT).Format("2006-01-02 15:04"); got != "2020-03-18 14:30" {
		t.Fatalf("closing = %s", got)
	}
	if got := opening.Time.In(PKT).Format("15:04"); got != "15:00" {
		t.Fatalf("opening = %s", got)
	}
}
