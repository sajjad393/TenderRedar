package extract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
)

// Classification is the routing decision for one record.
type Classification struct {
	Category   string   `json:"category"`
	Confidence float64  `json:"confidence"`
	Reasons    []string `json:"reasons"`
	// NeedsReview is set when the evidence is too thin to route automatically.
	// Such records are stored as pending_classification and raised in the
	// existing admin review queue — never dropped.
	NeedsReview bool `json:"needs_review"`
}

// Signals are what the classifier looks at. Every field is optional so the same
// function serves a page-title-only decision and a full record.
type Signals struct {
	Hint        string   // category chosen by the person who registered the site
	URL         string   // page or record URL
	Title       string   // record title
	Body        string   // a short excerpt, not the whole page
	FieldNames  []string // the extracted field names
	FieldValues map[string]string
	SiteName    string
	Method      string
}

// Category keywords. Deliberately small and readable: a keyword list that
// nobody can audit is how a real-estate site ends up in the tender directory.
var categoryKeywords = map[string][]string{
	CategoryTender: {
		"tender", "tenders", "procurement", "bid", "bidding", "rfp", "eoi",
		"quotation", "tender notice", "invitation to bid", "pre-qualification",
		"prequalification", "corrigendum", "bid security", "bidding document",
	},
	CategoryRealEstate: {
		"plot", "plots", "house", "apartment", "flat", "marla", "kanal",
		"property", "properties", "rent", "sale", "for sale", "bedroom", "sq yd",
		"commercial area", "residential", "bahria", "dha", "gulberg",
	},
	CategoryProduct: {
		"price", "add to cart", "in stock", "sku", "product", "products",
		"brand", "discount", "free delivery", "warranty", "model",
	},
	CategoryJob: {
		"job", "jobs", "career", "careers", "vacancy", "vacancies", "position",
		"apply now", "experience required", "qualification", "salary", "hiring",
		"internship", "recruitment",
	},
	CategoryNews: {
		"news", "article", "reported", "reporter", "editorial", "opinion",
		"published", "by ", "press release", "breaking",
	},
	CategoryEvent: {
		"event", "conference", "seminar", "workshop", "webinar", "expo",
		"registration", "venue", "ticket", "agenda",
	},
	CategoryBusinessListing: {
		"listing", "directory", "company", "companies", "contact", "phone",
		"address", "map", "reviews", "opening hours", "restaurant", "clinic",
	},
	CategoryEducation: {
		"admission", "admissions", "university", "college", "school", "course",
		"semester", "fee structure", "scholarship", "result", "examination",
		"matric", "intermediate", "bs ", "ms ",
	},
	CategoryGovernment: {
		"government", "ministry", "department", "authority", "municipal",
		"commission", "directorate", "public notice", "gazette", "circular",
	},
}

// urlPathHints look at the URL path, which is usually the most honest signal a
// site gives: a listing at /jobs/ is a job board whatever the titles look like.
var urlPathHints = map[string][]string{
	CategoryTender:          {"tender", "tenders", "procurement", "eprocure", "bids", "rfp"},
	CategoryRealEstate:      {"property", "properties", "plot", "plots", "real-estate", "homes"},
	CategoryProduct:         {"product", "products", "shop", "store", "catalog", "category"},
	CategoryJob:             {"job", "jobs", "career", "careers", "vacancy", "vacancies"},
	CategoryNews:            {"news", "article", "articles", "blog", "press"},
	CategoryEvent:           {"event", "events", "conference", "webinar"},
	CategoryBusinessListing: {"listing", "listings", "directory", "businesses", "restaurants"},
	CategoryEducation:       {"admission", "admissions", "course", "courses", "academics", "results"},
	CategoryGovernment:      {"gov", "public-notice", "notices", "circulars", "gazette"},
}

// fieldNameHints: the shape of the extracted data settles most arguments.
var fieldNameHints = map[string][]string{
	CategoryTender:          {"closing_date", "closing", "deadline", "reference", "reference_number", "bid_security", "procurement"},
	CategoryRealEstate:      {"price", "bedrooms", "beds", "baths", "area", "marla", "kanal", "location"},
	CategoryProduct:         {"price", "sku", "stock", "brand", "rating"},
	CategoryJob:             {"salary", "position", "experience", "qualification", "company", "location"},
	CategoryNews:            {"author", "published", "published_date", "category", "excerpt"},
	CategoryEvent:           {"venue", "date", "tickets", "agenda", "organizer"},
	CategoryBusinessListing: {"address", "phone", "rating", "reviews", "hours", "website"},
	CategoryEducation:       {"program", "degree", "semester", "fee", "admission_date"},
}

// Classify decides where a record belongs. The scoring is intentionally simple
// and inspectable: a person can read the reasons in the API response and see
// exactly why a record was routed where it was.
func Classify(s Signals) Classification {
	scores := map[string]float64{}
	reasons := map[string][]string{}

	add := func(cat string, weight float64, why string) {
		if cat == "" || !IsValidCategory(cat) {
			return
		}
		scores[cat] += weight
		if why != "" && weight >= 0.5 {
			reasons[cat] = append(reasons[cat], why)
		}
	}

	// 1. The registrant's hint is a prior, not an answer: 1.5 points is enough to
	// break a tie, not enough to beat a page that says "careers" everywhere.
	if s.Hint != "" {
		add(s.Hint, 1.5, "site category hint")
	}

	lowerURL := strings.ToLower(s.URL)
	pathOnly := lowerURL
	if i := strings.Index(lowerURL, "://"); i >= 0 {
		if j := strings.Index(lowerURL[i+3:], "/"); j >= 0 {
			pathOnly = lowerURL[i+3+j:]
		} else {
			pathOnly = "/"
		}
	}
	for cat, needles := range urlPathHints {
		for _, n := range needles {
			if strings.Contains(pathOnly, n) {
				add(cat, 1.2, "url path contains "+n)
				break
			}
		}
	}

	title := strings.ToLower(s.Title)
	body := strings.ToLower(s.Body)
	for cat, needles := range categoryKeywords {
		hits := 0
		for _, n := range needles {
			if strings.Contains(title, n) {
				add(cat, 1.0, "title mentions "+strings.TrimSpace(n))
				hits++
			}
			if body != "" && strings.Contains(body, n) {
				add(cat, 0.25, "")
				hits++
			}
			if hits >= 3 {
				break
			}
		}
	}

	fields := map[string]bool{}
	for _, f := range s.FieldNames {
		fields[strings.ToLower(strings.TrimSpace(f))] = true
	}
	for cat, needles := range fieldNameHints {
		hits := 0
		for _, n := range needles {
			if fields[n] {
				hits++
			}
		}
		if hits > 0 {
			add(cat, float64(hits)*0.6, "fields include "+strings.Join(matching(namesOf(s.FieldNames), needles), ", "))
		}
	}

	// 2. A stated deadline is the strongest single signal that a record is a
	// procurement opportunity: nobody puts a bid closing date on a news article.
	if hasClosingSignal(s) {
		add(CategoryTender, 2.0, "has a closing/deadline value")
	}

	// 3. Absolute winner.
	best, bestScore := "", 0.0
	for cat, sc := range scores {
		if sc > bestScore {
			best, bestScore = cat, sc
		}
	}
	if best == "" {
		return Classification{
			Category:    CategoryOther,
			Confidence:  0,
			Reasons:     []string{"no signal matched"},
			NeedsReview: true,
		}
	}

	// Confidence: how much of the total evidence points at the winner.
	total := 0.0
	for _, sc := range scores {
		total += sc
	}
	conf := 1.0
	if total > 0 {
		conf = bestScore / total
	}
	// A single weak signal is not a decision.
	needsReview := bestScore < 2.0 || conf < 0.45

	rs := reasons[best]
	if len(rs) > 6 {
		rs = rs[:6]
	}
	sort.Strings(rs)
	return Classification{
		Category:    best,
		Confidence:  round2(conf),
		Reasons:     rs,
		NeedsReview: needsReview,
	}
}

func hasClosingSignal(s Signals) bool {
	keys := []string{"closing", "closing_date", "deadline", "bid_opening", "submission_deadline", "due_date"}
	for _, k := range keys {
		if v, ok := s.FieldValues[k]; ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	for _, f := range s.FieldNames {
		lf := strings.ToLower(f)
		for _, k := range keys {
			if lf == k {
				return true
			}
		}
	}
	title := strings.ToLower(s.Title)
	return strings.Contains(title, "closing date") || strings.Contains(title, "last date")
}

func matching(have []string, needles []string) []string {
	var out []string
	for _, h := range have {
		for _, n := range needles {
			if strings.EqualFold(strings.TrimSpace(h), n) {
				out = append(out, h)
				break
			}
		}
	}
	return out
}

func namesOf(names []string) []string { return names }

func round2(f float64) float64 {
	return float64(int(f*100+0.5)) / 100
}

// ContentHash is the change-detection fingerprint. When the caller names
// match_fields only those are hashed, so a revision timestamp in the payload
// does not look like a content change on every run.
func ContentHash(fields map[string]string, matchFields []string) string {
	keys := matchFields
	if len(keys) == 0 {
		keys = make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
	}
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
		h.Write([]byte(strings.TrimSpace(fields[k])))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// DiffFields reports which fields changed between two versions, ignoring the
// "empty new value" case: a page that stops showing a price must not erase the
// price we already have.
func DiffFields(oldFields, newFields map[string]string, matchFields []string) (changed map[string]any, merged map[string]string) {
	keys := map[string]bool{}
	for k := range oldFields {
		keys[k] = true
	}
	for k := range newFields {
		keys[k] = true
	}
	merged = map[string]string{}
	for k := range keys {
		oldV := strings.TrimSpace(oldFields[k])
		newV := strings.TrimSpace(newFields[k])
		switch {
		case newV == "" && oldV != "":
			merged[k] = oldFields[k] // keep what we know
		case newV != oldV:
			merged[k] = newFields[k]
			if changed == nil {
				changed = map[string]any{}
			}
			changed[k] = map[string]string{"from": oldFields[k], "to": newFields[k]}
		default:
			merged[k] = newV
		}
	}
	// match_fields limit what counts as "changed" when the caller asked for it.
	if len(matchFields) > 0 && changed != nil {
		filtered := map[string]any{}
		want := map[string]bool{}
		for _, m := range matchFields {
			want[m] = true
		}
		for k, v := range changed {
			if want[k] {
				filtered[k] = v
			}
		}
		if len(filtered) == 0 {
			return nil, merged
		}
		return filtered, merged
	}
	return changed, merged
}

// FieldsJSON renders the field map for JSONB storage, dropping empty values so
// the record does not fill with "" that means "not shown today".
func FieldsJSON(fields map[string]string) ([]byte, error) {
	clean := make(map[string]string, len(fields))
	for k, v := range fields {
		if strings.TrimSpace(v) != "" {
			clean[k] = strings.TrimSpace(v)
		}
	}
	return json.Marshal(clean)
}
