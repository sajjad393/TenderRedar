// Package extract is the universal extraction engine: it turns a registered
// website plus a declarative config into structured records, without a code
// change per website.
//
// The design goal is that adding a site is *data*, not a deploy. A tender
// portal can still have a hand-written connector (internal/connectors) when its
// markup resists declarative rules, but nothing here depends on that.
//
// Everything risky is borrowed rather than reinvented:
//   - fetching goes through sources.Client, so robots.txt, per-host rate limits,
//     size caps, retries, the circuit breaker and the SSRF Guard (private-IP,
//     metadata-endpoint and redirect re-validation) apply to every user-supplied
//     URL exactly as they do to a government portal;
//   - storage is the existing content-addressed store;
//   - classification routes tender records into internal/ingestion, so a tender
//     found on a user-registered site lands in the same deduplicated, validated
//     pipeline as one found by a connector.
package extract

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Method is how a target is collected.
const (
	MethodHTML  = "html"
	MethodJSON  = "json_api"
	MethodRSS   = "rss"
	MethodXML   = "xml"
	MethodCSV   = "csv"
	MethodXLSX  = "xlsx"
	MethodPDF   = "pdf_text"
	MethodManul = "manual"
)

// Categories are the destinations a record can be routed to (request §6).
const (
	CategoryTender          = "tender"
	CategoryRealEstate      = "real_estate"
	CategoryProduct         = "product"
	CategoryJob             = "job"
	CategoryNews            = "news"
	CategoryEvent           = "event"
	CategoryBusinessListing = "business_listing"
	CategoryEducation       = "education"
	CategoryGovernment      = "government"
	CategoryOther           = "other"
)

// ValidCategories is also the database CHECK list; keep them in step.
var ValidCategories = []string{
	CategoryTender, CategoryRealEstate, CategoryProduct, CategoryJob, CategoryNews,
	CategoryEvent, CategoryBusinessListing, CategoryEducation, CategoryGovernment, CategoryOther,
}

// IsValidCategory reports whether c is routable.
func IsValidCategory(c string) bool {
	for _, v := range ValidCategories {
		if v == c {
			return true
		}
	}
	return false
}

// Field is one extracted value. Which knobs apply depends on Method:
// HTML uses Selector/Attribute, JSON/RSS use Path, CSV/XLSX use Column.
type Field struct {
	Name      string `json:"name"`
	From      string `json:"from,omitempty"`      // text | attr | html | path | const | url | template
	Selector  string `json:"selector,omitempty"`  // CSS selector (html)
	Attribute string `json:"attribute,omitempty"` // when From=attr
	Path      string `json:"path,omitempty"`      // dotted path for json/xml
	Column    string `json:"column,omitempty"`    // header name for csv/xlsx
	Value     string `json:"value,omitempty"`     // when From=const
	Multiple  bool   `json:"multiple,omitempty"`  // join all matches with " | "
	// Template composes a value from other fields: "{title} — {price}".
	Template []string `json:"template,omitempty"`
	Trim     *bool    `json:"trim,omitempty"`
	// Absolutise resolves relative URLs against the page URL (default true for
	// fields named like URLs; explicit here because guessing is worse).
	Absolute bool `json:"absolute,omitempty"`
	// Required marks a field whose absence makes the item unusable.
	Required bool `json:"required,omitempty"`
}

// Pagination describes how to walk beyond the first page.
type Pagination struct {
	// Mode: none | url_template | next_link | page_param
	Mode     string `json:"mode,omitempty"`
	Template string `json:"template,omitempty"` // url_template: https://x?page={page}
	Selector string `json:"selector,omitempty"` // next_link
	Start    int    `json:"start,omitempty"`
	MaxPages int    `json:"max_pages,omitempty"`
}

// Detail says whether each item needs a second fetch.
type Detail struct {
	Enabled     bool    `json:"enabled,omitempty"`
	URLField    string  `json:"url_field,omitempty"`    // which field holds the detail URL
	Fields      []Field `json:"fields,omitempty"`       // extra fields read from the detail page
	MaxFetches  int     `json:"max_fetches,omitempty"`  // per job; keeps a big site honest
	DelayMillis int     `json:"delay_millis,omitempty"` // politeness between detail fetches
}

// Config is the whole extraction spec, stored as JSONB on web_site_targets.
type Config struct {
	// Items describes where one record starts.
	ItemSelector string     `json:"item_selector,omitempty"` // html: selector for each item
	ItemsPath    string     `json:"items_path,omitempty"`    // json/rss/xml: path to the array
	Fields       []Field    `json:"fields,omitempty"`
	Pagination   Pagination `json:"pagination,omitempty"`
	Detail       Detail     `json:"detail,omitempty"`

	// CSV/XLSX options.
	Delimiter string `json:"delimiter,omitempty"`
	Sheet     string `json:"sheet,omitempty"`
	HasHeader *bool  `json:"has_header,omitempty"`

	// Identity and change detection.
	IDField        string   `json:"id_field,omitempty"`        // site's own record id
	CanonicalField string   `json:"canonical_field,omitempty"` // URL used as identity fallback
	TitleField     string   `json:"title_field,omitempty"`
	MatchFields    []string `json:"match_fields,omitempty"` // fields compared for change detection

	// Request behaviour.
	RenderJS    bool `json:"render_js,omitempty"`    // needs the Playwright renderer
	MaxPages    int  `json:"max_pages,omitempty"`    // hard cap regardless of pagination
	DetailPages int  `json:"detail_pages,omitempty"` // alias used by inspection suggestions

	// Classification prior from the person who registered the site. A hint, not
	// a decision: the classifier may still override it per record.
	CategoryHint string `json:"category_hint,omitempty"`
}

// Normalise fills defaults and trims whitespace. It is called on every load so
// a hand-written config and a suggested one behave identically.
func (c *Config) Normalise() {
	c.ItemSelector = strings.TrimSpace(c.ItemSelector)
	c.ItemsPath = strings.TrimSpace(c.ItemsPath)
	if c.Delimiter == "" {
		c.Delimiter = ","
	}
	// pagination.max_pages is the field an inspector or a person writes; the
	// config-level MaxPages is what the walk actually enforces. Keep them in
	// step, or "max_pages: 3" would be silently ignored.
	if c.Pagination.MaxPages > 0 && c.MaxPages <= 0 {
		c.MaxPages = c.Pagination.MaxPages
	}
	if c.MaxPages <= 0 {
		c.MaxPages = 5
	}
	if c.MaxPages > 50 {
		c.MaxPages = 50
	}
	if c.Detail.MaxFetches <= 0 {
		c.Detail.MaxFetches = 20
	}
	if c.Detail.DelayMillis <= 0 {
		c.Detail.DelayMillis = 250
	}
	if c.Detail.DelayMillis > 5000 {
		c.Detail.DelayMillis = 5000
	}
	if c.TitleField == "" {
		c.TitleField = "title"
	}
	// A hand-written config rarely names its link/title field, and a config
	// without canonical_field produced one record per page (every row falling
	// back to the page URL plus a slug). Pick the obvious field names up front.
	names := make(map[string]bool, len(c.Fields))
	for _, f := range c.Fields {
		names[strings.ToLower(strings.TrimSpace(f.Name))] = true
	}
	if c.CanonicalField == "" {
		for _, candidate := range []string{"url", "link", "source_url", "detail_url", "permalink", "href"} {
			if names[candidate] {
				c.CanonicalField = candidate
				break
			}
		}
	}
	if !names[strings.ToLower(c.TitleField)] {
		for _, candidate := range []string{"title", "name", "headline", "subject"} {
			if names[candidate] {
				c.TitleField = candidate
				break
			}
		}
	}
	if c.IDField == "" {
		for _, candidate := range []string{"id", "external_id", "reference", "reference_number", "sku"} {
			if names[candidate] {
				c.IDField = candidate
				break
			}
		}
	}
	for i := range c.Fields {
		c.Fields[i].Name = strings.TrimSpace(c.Fields[i].Name)
		if c.Fields[i].From == "" {
			c.Fields[i].From = inferFrom(c.Fields[i])
		}
	}
}

func inferFrom(f Field) string {
	switch {
	case f.Path != "":
		return "path"
	case f.Column != "":
		return "path"
	case f.Selector != "" && f.Attribute != "":
		return "attr"
	case f.Selector != "":
		return "text"
	case f.Value != "":
		return "const"
	default:
		return "text"
	}
}

// Validate is deliberately strict: a config that cannot work should be rejected
// when it is saved, not discovered at 03:00 by a job that reports zero records.
func (c *Config) Validate(method string) error {
	switch method {
	case MethodHTML:
		if c.ItemSelector == "" {
			return fmt.Errorf("html config needs item_selector (where one record starts)")
		}
	case MethodJSON, MethodRSS, MethodXML:
		if c.ItemsPath == "" {
			return fmt.Errorf("%s config needs items_path (where the records are)", method)
		}
	case MethodCSV, MethodXLSX:
		if len(c.Fields) == 0 {
			return fmt.Errorf("%s config needs at least one field mapping", method)
		}
	case MethodPDF, MethodManul:
		// nothing extra: PDF text and manual import produce fields by rule
	default:
		return fmt.Errorf("unknown extraction method %q", method)
	}
	if len(c.Fields) == 0 && method != MethodCSV && method != MethodXLSX {
		return fmt.Errorf("config needs at least one field")
	}
	if c.CategoryHint != "" && !IsValidCategory(c.CategoryHint) {
		return fmt.Errorf("unknown category %q", c.CategoryHint)
	}
	seen := map[string]bool{}
	for _, f := range c.Fields {
		if f.Name == "" {
			return fmt.Errorf("every field needs a name")
		}
		if seen[f.Name] {
			return fmt.Errorf("duplicate field %q", f.Name)
		}
		seen[f.Name] = true
		if f.From == "attr" && f.Attribute == "" {
			return fmt.Errorf("field %q reads an attribute but names none", f.Name)
		}
		if (f.From == "path") && f.Path == "" && f.Column == "" {
			return fmt.Errorf("field %q needs path or column", f.Name)
		}
	}
	if c.CanonicalField != "" && !seen[c.CanonicalField] {
		return fmt.Errorf("canonical_field %q is not one of the fields", c.CanonicalField)
	}
	if c.Detail.Enabled {
		if c.Detail.URLField == "" {
			return fmt.Errorf("detail.enabled needs detail.url_field")
		}
		if !seen[c.Detail.URLField] {
			return fmt.Errorf("detail.url_field %q is not one of the fields", c.Detail.URLField)
		}
	}
	switch c.Pagination.Mode {
	case "", "none", "next_link", "url_template":
	default:
		return fmt.Errorf("unknown pagination mode %q", c.Pagination.Mode)
	}
	if c.Pagination.Mode == "url_template" && !strings.Contains(c.Pagination.Template, "{page}") {
		return fmt.Errorf("pagination template must contain {page}")
	}
	if c.Pagination.Mode == "next_link" && c.Pagination.Selector == "" {
		return fmt.Errorf("next_link pagination needs a selector")
	}
	return nil
}

// Item is one extracted record before classification and persistence.
type Item struct {
	ExternalID   string
	CanonicalURL string
	SourceURL    string
	Title        string
	Fields       map[string]string
	Raw          map[string]any
	// DetailError records a failed detail fetch so the job can report partial
	// success instead of pretending the record is complete.
	DetailError string
}

// Page is one fetched document plus what we know about where it came from.
type Page struct {
	URL         string
	ContentType string
	Body        []byte
	Status      int
	FetchedAt   time.Time
	// Rendered says the bytes came from the JS renderer, not the raw response.
	Rendered bool
}

// toAbsolute resolves a possibly-relative URL against the page it was found on.
// It returns the input unchanged when it is already absolute or empty; a bad
// base is not an error worth failing a record over.
func toAbsolute(base, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return ref
	}
	if u.IsAbs() {
		return u.String()
	}
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	return b.ResolveReference(u).String()
}

// marshalConfig is the canonical JSON used for the config version hash, so a
// reordering of keys does not look like an edit.
func marshalConfig(c Config) []byte {
	b, _ := json.Marshal(c)
	return b
}
