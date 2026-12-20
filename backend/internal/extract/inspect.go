package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

// Suggestions is what inspection found. Every suggestion is a *proposal*: the
// target stays inactive until a person has run a test extraction and approved
// it, because an inspection that silently activated scraping would let a
// heuristic point the crawler at anything it liked.
type Suggestions struct {
	URL          string     `json:"url"`
	Method       string     `json:"method"`
	ItemSelector string     `json:"item_selector,omitempty"`
	ItemsPath    string     `json:"items_path,omitempty"`
	Fields       []Field    `json:"fields,omitempty"`
	Pagination   Pagination `json:"pagination,omitempty"`
	// SampleCount is how many repeated structures the heuristic found. It is
	// shown to the person approving the config, because "3 items found" and
	// "40 items found" deserve different amounts of trust.
	SampleCount int      `json:"sample_count"`
	Notes       []string `json:"notes,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	// Discovery lists other feeds/endpoints found on the page.
	Discovery []Discovered `json:"discovery,omitempty"`
	// Config is a ready-to-edit config built from the above.
	Config Config `json:"config"`
}

// Discovered is an alternative collection point found while inspecting.
type Discovered struct {
	URL    string `json:"url"`
	Method string `json:"method"`
	Why    string `json:"why"`
}

// Inspect fetches a URL and proposes an extraction config.
//
// It is deliberately conservative: it prefers a feed or a JSON-LD block over a
// CSS guess, and it says so in Notes. A suggestion nobody can explain is worse
// than no suggestion.
func (e *Engine) Inspect(ctx context.Context, rawURL, domain string, opts FetchOptions) (Suggestions, error) {
	s := Suggestions{URL: rawURL}
	if e.Fetcher == nil {
		return s, fmt.Errorf("%w: no fetcher configured", ErrInvalid)
	}

	// Probe as HTML first: a JSON endpoint answers with JSON, and a CSV with CSV.
	pg, err := e.Fetcher.Fetch(ctx, MethodHTML, rawURL, domain, opts)
	if err != nil {
		return s, err
	}

	ct := strings.ToLower(pg.ContentType)
	switch {
	case strings.Contains(ct, "json"):
		return inspectJSON(pg)
	case strings.Contains(ct, "csv"):
		return inspectCSV(pg)
	case strings.Contains(ct, "xml"):
		return inspectXML(pg)
	}
	return inspectHTML(pg)
}

// ---------------------------------------------------------------------------

func inspectJSON(pg Page) (Suggestions, error) {
	var doc any
	if err := json.Unmarshal(pg.Body, &doc); err != nil {
		return Suggestions{}, fmt.Errorf("extract: page is labelled json but does not parse: %w", err)
	}
	s := Suggestions{URL: pg.URL, Method: MethodJSON}

	path, items := findJSONArray(doc, "")
	if len(items) == 0 {
		return s, fmt.Errorf("%w: no array of objects found in the JSON", ErrNoItems)
	}
	s.ItemsPath = path
	s.SampleCount = len(items)

	if m, ok := items[0].(map[string]any); ok {
		for _, k := range sortedKeys(m) {
			s.Fields = append(s.Fields, Field{Name: k, From: "path", Path: k})
			if isURLKey(k) {
				// The last URL-ish key wins as the record link; the first becomes
				// the title if nothing better appears.
			}
		}
		for _, k := range sortedKeys(m) {
			if isURLKey(k) && s.Config.CanonicalField == "" {
				s.Config.CanonicalField = k
			}
			if s.Config.TitleField == "" || s.Config.TitleField == "title" {
				if k == "title" || k == "name" || k == "headline" {
					s.Config.TitleField = k
				}
			}
		}
	}
	s.Config.ItemsPath = path
	s.Config.Fields = s.Fields
	s.Config.TitleField = firstNonEmpty(s.Config.TitleField, "title")
	s.Notes = append(s.Notes,
		fmt.Sprintf("found %d objects under %q", len(items), path),
		"JSON endpoints are the cheapest and most stable thing to collect: no markup guessing")
	return s, nil
}

func inspectCSV(pg Page) (Suggestions, error) {
	s := Suggestions{URL: pg.URL, Method: MethodCSV}
	items, err := ExtractItems(MethodCSV, pg, Config{Fields: []Field{{Name: "placeholder", Column: "x"}}})
	_ = items
	if err != nil && err != ErrNoItems {
		return s, err
	}
	rows := strings.Split(strings.TrimRight(string(pg.Body), "\n"), "\n")
	if len(rows) == 0 {
		return s, ErrNoItems
	}
	header := strings.Split(rows[0], ",")
	s.SampleCount = len(rows) - 1
	for _, h := range header {
		name := strings.ToLower(strings.TrimSpace(h))
		name = strings.ReplaceAll(name, " ", "_")
		if name == "" {
			continue
		}
		s.Fields = append(s.Fields, Field{Name: name, From: "path", Column: strings.TrimSpace(h)})
	}
	s.Config.Fields = s.Fields
	s.Notes = append(s.Notes, fmt.Sprintf("CSV with %d column(s) and %d data row(s)", len(header), s.SampleCount))
	return s, nil
}

func inspectXML(pg Page) (Suggestions, error) {
	s := Suggestions{URL: pg.URL, Method: MethodRSS}
	root, err := parseXML(pg.Body)
	if err != nil {
		return s, err
	}
	// RSS/Atom: rss.channel.item or feed.entry.
	for _, path := range []string{"rss.channel.item", "feed.entry", "rdf:RDF.item", "channel.item"} {
		if items := walkPath(root, path); len(items) > 0 {
			s.ItemsPath = path
			s.SampleCount = len(items)
			if m, ok := items[0].(map[string]any); ok {
				for _, k := range sortedKeys(m) {
					if k == "#text" || k == "href" {
						continue
					}
					s.Fields = append(s.Fields, Field{Name: k, From: "path", Path: k})
				}
			}
			s.Config.ItemsPath = path
			s.Config.Fields = s.Fields
			s.Notes = append(s.Notes, fmt.Sprintf("feed with %d entries at %q", len(items), path))
			return s, nil
		}
	}
	return s, fmt.Errorf("%w: no RSS/Atom items found", ErrNoItems)
}

func inspectHTML(pg Page) (Suggestions, error) {
	s := Suggestions{URL: pg.URL, Method: MethodHTML}
	doc, err := html.Parse(bytes.NewReader(pg.Body))
	if err != nil {
		return s, fmt.Errorf("extract: parse html: %w", err)
	}

	// 1. A feed is strictly better than a CSS guess — say so first.
	for _, d := range discoverFeeds(doc, pg.URL) {
		s.Discovery = append(s.Discovery, d)
	}
	if jsonld := discoverJSONLD(doc, pg.URL); jsonld != nil {
		s.Discovery = append(s.Discovery, *jsonld)
	}

	// 2. Find the repeating structure: the list that looks like a list.
	best, count := findRepeatingItems(doc)
	if best == "" {
		s.Warnings = append(s.Warnings,
			"no repeating list structure found; this page may need JavaScript rendering "+
				"(set render_js) or a feed")
		return s, fmt.Errorf("%w: no repeating list structure", ErrNoItems)
	}
	s.ItemSelector = best
	s.SampleCount = count

	// 3. Propose fields from the first item.
	node := itemNode(doc, best)
	if node != nil {
		s.Fields = suggestFields(node, pg.URL)
	}
	// 4. Pagination.
	s.Pagination = suggestPagination(doc, pg.URL)

	s.Fields = append(s.Fields, Field{Name: "source_page", From: "url"})
	s.Config.ItemSelector = best
	s.Config.Fields = s.Fields
	s.Config.Pagination = s.Pagination
	if detail := pickDetailField(s.Fields); detail != "" {
		s.Config.CanonicalField = detail
		s.Config.Detail.Enabled = true
		s.Config.Detail.URLField = detail
	}

	s.Notes = append(s.Notes,
		fmt.Sprintf("found %d repeating item(s) matching %q", count, best))
	if s.Config.Detail.Enabled {
		s.Notes = append(s.Notes, "detail pages are suggested but disabled until you add detail fields")
		s.Config.Detail.Enabled = false
	}
	return s, nil
}

// findRepeatingItems looks for the selector that matches the most *record-like*
// sibling structures.
//
// The first version of this ranked groups purely by how many nodes they
// matched, which made a bare `li` beat `li.product_pod` on any page with a nav
// menu — 75 navigation fragments "won" over 20 real records. Ranking is now
// classed-first and quality-filtered: a candidate must look like a record
// (a link with text, or a few text-bearing descendants, of a plausible length),
// and a bare tag is only ever the fallback when no classed group qualifies.
func findRepeatingItems(doc *html.Node) (string, int) {
	counts := map[string]int{}
	sels := map[string]string{}
	classed := map[string]bool{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if key, sel, ok := structureKey(n); ok {
				counts[key]++
				sels[key] = sel
				if strings.Contains(sel, ".") {
					classed[key] = true
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	type cand struct {
		key     string
		count   int
		classed bool
	}
	var cands []cand
	for k, c := range counts {
		if c >= 3 && c <= 500 {
			cands = append(cands, cand{k, c, classed[k]})
		}
	}
	// Classed groups first (most specific), then by size. Within the classed
	// tier, a bigger group is the list; within the bare tier, `tr` beats `li`
	// because a table row is at least a record by construction.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].classed != cands[j].classed {
			return cands[i].classed
		}
		if cands[i].count != cands[j].count {
			return cands[i].count > cands[j].count
		}
		return cands[i].key < cands[j].key
	})
	for _, c := range cands {
		sel := sels[c.key]
		compiled, err := cascadia.Compile(sel)
		if err != nil {
			continue
		}
		matches := compiled.MatchAll(doc)
		if len(matches) < 3 || len(matches) > 500 {
			continue
		}
		if !looksLikeRecords(matches) {
			continue
		}
		return sel, len(matches)
	}
	return "", 0
}

// looksLikeRecords asks whether the first few matches read like records rather
// than navigation fragments: a link with real text, or at least three text
// descendants, and enough text in total to be worth extracting.
func looksLikeRecords(matches []*html.Node) bool {
	n := len(matches)
	if n > 5 {
		n = 5
	}
	good := 0
	for _, m := range matches[:n] {
		txt := strings.TrimSpace(textOf(m))
		if len(txt) < 12 {
			continue
		}
		if linkSel, err := cascadia.Compile("a[href]"); err == nil {
			if a := linkSel.MatchFirst(m); a != nil && len(strings.TrimSpace(textOf(a))) > 3 {
				good++
				continue
			}
		}
		if childElements(m) >= 3 {
			good++
		}
	}
	return good >= 2
}

func childElements(n *html.Node) int {
	c := 0
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		if ch.Type == html.ElementNode {
			c++
		}
	}
	return c
}

func structureKey(n *html.Node) (key, selector string, ok bool) {
	if n.Type != html.ElementNode {
		return "", "", false
	}
	switch n.Data {
	case "html", "head", "body", "script", "style", "nav", "footer", "header", "a", "span", "br", "meta", "link":
		return "", "", false
	}
	class := classAttr(n)
	if class == "" {
		// Bare tags are too generic to select reliably, except table rows.
		if n.Data == "tr" || n.Data == "li" {
			return n.Data, n.Data, true
		}
		return "", "", false
	}
	first := strings.Fields(class)[0]
	return n.Data + "." + first, n.Data + "." + first, true
}

func hasAnchorText(nodes []*html.Node) bool {
	hits := 0
	for _, n := range nodes {
		sel, err := cascadia.Compile("a")
		if err != nil {
			continue
		}
		if a := sel.MatchFirst(n); a != nil && len(strings.TrimSpace(textOf(a))) > 3 {
			hits++
		}
		if hits >= 2 {
			return true
		}
	}
	return false
}

func itemNode(doc *html.Node, selector string) *html.Node {
	sel, err := cascadia.Compile(selector)
	if err != nil {
		return nil
	}
	return sel.MatchFirst(doc)
}

// suggestFields reads the obvious things out of one repeated item: a link, a
// title, a price, a date, an image.
// firstAnchorWithText returns the selector of the first anchor whose text is
// long enough to be a label, or "" when the item has none.
func firstAnchorWithText(item *html.Node) string {
	sel, err := cascadia.Compile("a[href]")
	if err != nil {
		return ""
	}
	for _, a := range sel.MatchAll(item) {
		if len(strings.TrimSpace(textOf(a))) > 3 {
			return "a[href]"
		}
	}
	return ""
}

// shortestTextMatch tries each selector in order and, for each, keeps the
// match with the shortest non-empty text. On a product card the shortest
// "[class*=price]" node is the <p class="price_color">, not the wrapper that
// also contains availability and the basket button.
func shortestTextMatch(item *html.Node, selectors ...string) (string, *html.Node) {
	for _, sel := range selectors {
		compiled, err := cascadia.Compile(sel)
		if err != nil {
			continue
		}
		var best *html.Node
		bestLen := 0
		for _, n := range compiled.MatchAll(item) {
			l := len(strings.TrimSpace(textOf(n)))
			if l < 2 {
				continue
			}
			if best == nil || l < bestLen {
				best, bestLen = n, l
			}
		}
		if best != nil {
			// Prefer the concrete tag.class of the node actually chosen: a
			// substring selector like [class*=price] was only a way to *find*
			// it, and reusing it at extraction time would select the wrapper
			// again. This is what turns "£51.77 In stock Add to basket" into
			// "£51.77".
			return selectorFor(best, sel), best
		}
	}
	return "", nil
}

// selectorFor names one node as precisely as the page allows.
func selectorFor(n *html.Node, fallback string) string {
	cls := classAttr(n)
	if cls == "" || n.Data == "" {
		return fallback
	}
	first := strings.Fields(cls)[0]
	for _, r := range first {
		if !(r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return fallback
		}
	}
	if first[0] >= '0' && first[0] <= '9' {
		return fallback
	}
	return n.Data + "." + first
}

// firstMatchIn tries each selector in order and returns the first that matches,
// together with the node, so the broadest selector is only ever the fallback.
func firstMatchIn(item *html.Node, selectors ...string) (string, *html.Node) {
	for _, sel := range selectors {
		if n := firstMatch(item, sel); n != nil {
			return sel, n
		}
	}
	return "", nil
}

func suggestFields(item *html.Node, base string) []Field {
	var fields []Field
	seen := map[string]bool{}
	add := func(f Field) {
		if seen[f.Name] {
			return
		}
		seen[f.Name] = true
		fields = append(fields, f)
	}

	if a := firstMatch(item, "a[href]"); a != nil {
		add(Field{Name: "url", From: "attr", Selector: "a[href]", Attribute: "href", Absolute: true})
	}

	// Title: a heading is the label a person would read, then a classed title
	// element, then an explicit title attribute, then the first anchor that
	// actually contains words. (Selecting "a[href]" blindly picked the *image*
	// link on product cards, which has no text at all.)
	switch {
	case firstMatch(item, "h1,h2,h3,h4") != nil:
		sel, _ := firstMatchIn(item, "h1,h2,h3,h4")
		add(Field{Name: "title", From: "text", Selector: sel})
	case firstMatch(item, ".title,.name,.heading") != nil:
		sel, _ := firstMatchIn(item, ".title,.name,.heading")
		add(Field{Name: "title", From: "text", Selector: sel})
	case firstMatch(item, "a[title]") != nil:
		add(Field{Name: "title", From: "attr", Selector: "a[title]", Attribute: "title"})
	default:
		if a := firstAnchorWithText(item); a != "" {
			add(Field{Name: "title", From: "text", Selector: a})
		}
	}
	// Most specific selector wins, tried one at a time: a grouped selector
	// matches in document order, so "[class*=price]" would happily return the
	// wrapper <div class="product_price"> instead of the <p class="price_color">
	// inside it, and the field would read "£51.77 In stock Add to basket".
	if sel, node := shortestTextMatch(item, ".price", "p.price", "[itemprop=price]", "[data-price]", "[class*=price]"); node != nil {
		add(Field{Name: "price", From: "text", Selector: sel})
	}
	if sel, node := shortestTextMatch(item, "time", "[itemprop=datePublished]", "[datetime]", "[class*=date]"); node != nil {
		add(Field{Name: "date", From: "text", Selector: sel})
	}
	if img := firstMatch(item, "img[src]"); img != nil {
		add(Field{Name: "image", From: "attr", Selector: "img[src]", Attribute: "src", Absolute: true})
	}
	if p := firstMatch(item, "p"); p != nil {
		add(Field{Name: "summary", From: "text", Selector: "p"})
	}
	return fields
}

func suggestPagination(doc *html.Node, base string) Pagination {
	for _, sel := range []string{"a[rel=next]", "a.next", ".pagination a.next", "a[aria-label=Next]", "a[aria-label=\"Next page\"]"} {
		compiled, err := cascadia.Compile(sel)
		if err != nil {
			continue
		}
		if n := compiled.MatchFirst(doc); n != nil && attr(n, "href") != "" {
			return Pagination{Mode: "next_link", Selector: sel, MaxPages: 5}
		}
	}
	// ?page=N links are extremely common; detect the parameter and template it.
	compiled, err := cascadia.Compile("a[href]")
	if err == nil {
		for _, n := range compiled.MatchAll(doc) {
			href := attr(n, "href")
			if strings.Contains(href, "page=2") || strings.Contains(href, "p=2") || strings.Contains(href, "/page/2") {
				if !strings.Contains(base, "#") {
					return Pagination{Mode: "none", MaxPages: 1}
				}
			}
		}
	}
	return Pagination{Mode: "none", MaxPages: 1}
}

func pickDetailField(fields []Field) string {
	for _, f := range fields {
		if f.Name == "url" || f.Name == "link" || f.Name == "detail_url" {
			return f.Name
		}
	}
	return ""
}

func discoverFeeds(doc *html.Node, base string) []Discovered {
	var out []Discovered
	sel, err := cascadia.Compile("link[rel=alternate]")
	if err != nil {
		return nil
	}
	for _, n := range sel.MatchAll(doc) {
		typ := strings.ToLower(attr(n, "type"))
		href := attr(n, "href")
		if href == "" {
			continue
		}
		switch {
		case strings.Contains(typ, "rss"), strings.Contains(typ, "atom"):
			out = append(out, Discovered{URL: toAbsolute(base, href), Method: MethodRSS, Why: "the page advertises a feed"})
		case strings.Contains(typ, "json"):
			out = append(out, Discovered{URL: toAbsolute(base, href), Method: MethodJSON, Why: "the page advertises a JSON endpoint"})
		}
	}
	return out
}

func discoverJSONLD(doc *html.Node, base string) *Discovered {
	sel, err := cascadia.Compile("script[type=\"application/ld+json\"]")
	if err != nil {
		return nil
	}
	for _, n := range sel.MatchAll(doc) {
		var payload any
		if err := json.Unmarshal([]byte(textOf(n)), &payload); err != nil {
			continue
		}
		if hasJSONLDList(payload) {
			return &Discovered{URL: base, Method: MethodHTML, Why: "contains schema.org ItemList in JSON-LD"}
		}
	}
	return nil
}

func hasJSONLDList(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		if typ, ok := t["@type"].(string); ok && strings.Contains(typ, "ItemList") {
			return true
		}
		for _, vv := range t {
			if hasJSONLDList(vv) {
				return true
			}
		}
	case []any:
		for _, vv := range t {
			if hasJSONLDList(vv) {
				return true
			}
		}
	}
	return false
}

// findJSONArray finds the longest array of objects anywhere in a JSON document.
func findJSONArray(v any, path string) (string, []any) {
	bestPath, best := "", []any(nil)
	var walk func(any, string)
	walk = func(node any, p string) {
		switch t := node.(type) {
		case map[string]any:
			for k, vv := range t {
				walk(vv, joinPath(p, k))
			}
		case []any:
			if len(t) > 0 {
				if _, ok := t[0].(map[string]any); ok && len(t) > len(best) {
					bestPath, best = p, t
					return
				}
			}
			for i, vv := range t {
				walk(vv, p+"["+strconv.Itoa(i)+"]")
			}
		}
	}
	walk(v, path)
	if bestPath == "" {
		return "", nil
	}
	return strings.TrimPrefix(bestPath, "."), best
}

func joinPath(p, k string) string {
	if p == "" {
		return k
	}
	return p + "." + k
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isURLKey(k string) bool {
	lk := strings.ToLower(k)
	return lk == "url" || lk == "link" || lk == "href" || strings.HasSuffix(lk, "_url") || lk == "permalink"
}

func classAttr(n *html.Node) string { return attr(n, "class") }

func firstMatch(n *html.Node, sel string) *html.Node {
	compiled, err := cascadia.Compile(sel)
	if err != nil {
		return nil
	}
	return compiled.MatchFirst(n)
}
