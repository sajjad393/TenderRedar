package extract

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/cascadia"
	"github.com/xuri/excelize/v2"
	"golang.org/x/net/html"
)

// ErrNoItems means the page parsed cleanly but produced nothing. It is kept
// distinct from a parse error because "0 records" is the single most common
// silent failure of a scraper: a successful HTTP response that yields nothing
// must never be reported as a successful run.
var ErrNoItems = errors.New("extract: no items found")

// ExtractItems runs the adapter for a method over one page.
func ExtractItems(method string, page Page, cfg Config) ([]Item, error) {
	cfg.Normalise()
	switch method {
	case MethodHTML:
		return htmlItems(page, cfg)
	case MethodJSON:
		return jsonItems(page, cfg)
	case MethodRSS, MethodXML:
		return xmlItems(page, cfg)
	case MethodCSV:
		return csvItems(page, cfg)
	case MethodXLSX:
		return xlsxItems(page, cfg)
	case MethodPDF:
		return pdfItems(page, cfg)
	default:
		return nil, fmt.Errorf("extract: unsupported method %q", method)
	}
}

// NextPageURL returns the next page to fetch, or "" when there is none.
func NextPageURL(method string, page Page, cfg Config, current int) string {
	cfg.Normalise()
	switch cfg.Pagination.Mode {
	case "url_template":
		start := cfg.Pagination.Start
		if start == 0 {
			start = 1
		}
		// current is 1-based: page 1 of a 3-page walk is followed by page 2,
		// and page 3 has no successor.
		target := start + current
		if current >= cfg.MaxPages || target > start+cfg.MaxPages-1 {
			return ""
		}
		return strings.ReplaceAll(cfg.Pagination.Template, "{page}", strconv.Itoa(target))
	case "next_link":
		if method != MethodHTML {
			return ""
		}
		if current+1 >= cfg.MaxPages {
			return ""
		}
		doc, err := html.Parse(bytes.NewReader(page.Body))
		if err != nil {
			return ""
		}
		sel, err := cascadia.Compile(cfg.Pagination.Selector)
		if err != nil {
			return ""
		}
		if n := sel.MatchFirst(doc); n != nil {
			if href := attr(n, "href"); href != "" {
				return toAbsolute(page.URL, href)
			}
		}
		return ""
	default:
		return ""
	}
}

// ---------------------------------------------------------------------------
// HTML
// ---------------------------------------------------------------------------

func htmlItems(page Page, cfg Config) ([]Item, error) {
	doc, err := html.Parse(bytes.NewReader(page.Body))
	if err != nil {
		return nil, fmt.Errorf("extract: parse html: %w", err)
	}
	sel, err := cascadia.Compile(cfg.ItemSelector)
	if err != nil {
		return nil, fmt.Errorf("extract: item_selector %q: %w", cfg.ItemSelector, err)
	}
	nodes := sel.MatchAll(doc)
	if len(nodes) == 0 {
		return nil, ErrNoItems
	}

	items := make([]Item, 0, len(nodes))
	for _, n := range nodes {
		it := Item{Fields: map[string]string{}, SourceURL: page.URL}
		for _, f := range cfg.Fields {
			it.Fields[f.Name] = htmlField(n, page.URL, f)
		}
		finishItem(&it, cfg, page.URL)
		if it.Title == "" && it.CanonicalURL == "" {
			continue
		}
		items = append(items, it)
	}
	if len(items) == 0 {
		return nil, ErrNoItems
	}
	return items, nil
}

func htmlField(root *html.Node, base string, f Field) string {
	switch f.From {
	case "const":
		return f.Value
	case "url":
		return base
	case "template":
		return ""
	default:
	}
	sel, err := cascadia.Compile(f.Selector)
	if err != nil {
		return ""
	}
	if f.Multiple {
		var parts []string
		for _, n := range sel.MatchAll(root) {
			if v := nodeValue(n, f); v != "" {
				parts = append(parts, v)
			}
		}
		return strings.Join(parts, " | ")
	}
	n := sel.MatchFirst(root)
	if n == nil {
		return ""
	}
	v := nodeValue(n, f)
	if f.Absolute && v != "" {
		v = toAbsolute(base, v)
	}
	return v
}

func nodeValue(n *html.Node, f Field) string {
	var v string
	switch f.From {
	case "attr":
		v = attr(n, f.Attribute)
	case "html":
		var b strings.Builder
		renderInnerHTML(&b, n)
		v = b.String()
	default:
		v = textOf(n)
	}
	if f.Trim != nil && !*f.Trim {
		return v
	}
	return strings.Join(strings.Fields(v), " ")
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	// A relative href with no attribute match is common on malformed markup;
	// returning "" is the honest answer.
	return ""
}

func textOf(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(x *html.Node) {
		if x.Type == html.TextNode {
			b.WriteString(x.Data)
		}
		// Script and style bodies are not content, whatever the selector says.
		if x.Type == html.ElementNode && (x.Data == "script" || x.Data == "style") {
			return
		}
		for c := x.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func renderInnerHTML(b *strings.Builder, n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		_ = html.Render(b, c)
	}
}

// ---------------------------------------------------------------------------
// JSON
// ---------------------------------------------------------------------------

func jsonItems(page Page, cfg Config) ([]Item, error) {
	var doc any
	if err := json.Unmarshal(page.Body, &doc); err != nil {
		return nil, fmt.Errorf("extract: parse json: %w", err)
	}
	nodes := walkPath(doc, cfg.ItemsPath)
	if len(nodes) == 0 {
		return nil, ErrNoItems
	}
	items := make([]Item, 0, len(nodes))
	for _, n := range nodes {
		m, ok := n.(map[string]any)
		if !ok {
			// A bare array of scalars still deserves to be collected.
			m = map[string]any{"value": n}
		}
		items = append(items, mapItem(m, cfg, page.URL))
	}
	if len(items) == 0 {
		return nil, ErrNoItems
	}
	return items, nil
}

func mapItem(m map[string]any, cfg Config, base string) Item {
	it := Item{Fields: map[string]string{}, SourceURL: base, Raw: m}
	// No field list means "take everything this object offers", which is what a
	// JSON endpoint or a feed needs: the keys are the schema.
	if len(cfg.Fields) == 0 {
		for _, k := range sortedKeys(m) {
			switch m[k].(type) {
			case map[string]any, []any:
				continue // nested structures are reachable through items_path
			}
			if v := stringifyOne(m[k]); v != "" {
				it.Fields[k] = v
			}
		}
	}
	for _, f := range cfg.Fields {
		v := ""
		switch f.From {
		case "const":
			v = f.Value
		case "url":
			v = base
		default:
			path := f.Path
			if path == "" {
				path = f.Column
			}
			if path == "" {
				path = f.Name
			}
			v = stringify(walkPath(m, path))
		}
		if f.Absolute && v != "" {
			v = toAbsolute(base, v)
		}
		it.Fields[f.Name] = v
	}
	// Fields the config did not name: a feed says <link>, an API says "url", an
	// Atom entry puts the link in an href attribute. Any of them is a better
	// identity than "the page URL plus a slug of the title".
	if it.CanonicalURL == "" {
		for _, k := range []string{"url", "link", "href", "permalink", "detail_url", "source_url"} {
			if v := strings.TrimSpace(it.Fields[k]); v != "" {
				it.CanonicalURL = toAbsolute(base, v)
				break
			}
		}
	}
	if it.Title == "" {
		for _, k := range []string{"title", "name", "headline", "subject", "label"} {
			if v := strings.TrimSpace(it.Fields[k]); v != "" {
				it.Title = truncate(v, 300)
				break
			}
		}
	}
	finishItem(&it, cfg, base)
	return it
}

// walkPath resolves "a.b[0].c", "items[*].title" and plain keys. Returns a slice
// for wildcards, nil when nothing matches. Deliberately not a general JSONPath
// implementation: filters and scripting expressions are not needed to read a
// product listing and would be a scripting surface we do not want next to a
// fetcher.
func walkPath(v any, path string) []any {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if path == "$" {
		return []any{v}
	}
	path = strings.TrimPrefix(path, "$.")
	segs := strings.Split(path, ".")
	cur := []any{v}
	for _, seg := range segs {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		wildcard := strings.HasSuffix(seg, "[*]")
		if wildcard {
			seg = strings.TrimSuffix(seg, "[*]")
		}
		var next []any
		for _, c := range cur {
			if seg != "" {
				m, ok := c.(map[string]any)
				if !ok {
					continue
				}
				c = m[seg]
			}
			if wildcard {
				if arr, ok := c.([]any); ok {
					next = append(next, arr...)
				}
				continue
			}
			next = append(next, c)
		}
		cur = next
		if len(cur) == 0 {
			return nil
		}
	}
	// Flatten a final array so items_path "data.items" works whether or not the
	// caller wrote the wildcard.
	var flat []any
	for _, c := range cur {
		if arr, ok := c.([]any); ok {
			flat = append(flat, arr...)
			continue
		}
		flat = append(flat, c)
	}
	return flat
}

func stringify(vals []any) string {
	if len(vals) == 0 {
		return ""
	}
	if len(vals) > 1 {
		parts := make([]string, 0, len(vals))
		for _, v := range vals {
			if s := stringifyOne(v); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " | ")
	}
	return stringifyOne(vals[0])
}

func stringifyOne(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.Join(strings.Fields(t), " ")
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case time.Time:
		return t.Format(time.RFC3339)
	case map[string]any, []any:
		b, err := json.Marshal(t)
		if err != nil {
			return ""
		}
		return string(b)
	default:
		return fmt.Sprintf("%v", t)
	}
}

// ---------------------------------------------------------------------------
// XML / RSS
// ---------------------------------------------------------------------------

func xmlItems(page Page, cfg Config) ([]Item, error) {
	root, err := parseXML(page.Body)
	if err != nil {
		return nil, err
	}
	// An RSS or Atom feed is the most common XML source by a wide margin, and
	// nobody should have to hand-write items_path="rss.channel.item" to read
	// one. Try the standard shapes when the config is silent.
	paths := []string{cfg.ItemsPath}
	if cfg.ItemsPath == "" {
		paths = []string{
			"rss.channel.item", "channel.item", "feed.entry", "rdf.RDF.item",
			"item", "entry", "items.item", "response.results.result",
		}
	}
	var nodes []any
	for _, p := range paths {
		if p == "" {
			continue
		}
		if got := walkPath(root, p); len(got) > 0 {
			nodes = got
			break
		}
	}
	if len(nodes) == 0 {
		return nil, ErrNoItems
	}
	items := make([]Item, 0, len(nodes))
	for _, n := range nodes {
		m, ok := n.(map[string]any)
		if !ok {
			m = map[string]any{"value": n}
		}
		items = append(items, mapItem(m, cfg, page.URL))
	}
	if len(items) == 0 {
		return nil, ErrNoItems
	}
	return items, nil
}

// parseXML turns XML into the same map[string]any shape JSON produces, so one
// path syntax serves RSS, Atom and ordinary XML feeds.
func parseXML(body []byte) (any, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = false
	// Feeds declare charsets we have no converter for (windows-1256 on a few
	// Pakistani portals). Falling back to the bytes as-is is better than failing
	// the whole page: worst case a diacritic is wrong, the record still exists.
	dec.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil
	}
	var stack []map[string]any
	var root map[string]any
	var text strings.Builder

	appendValue := func(m map[string]any, key string, val any) {
		existing, ok := m[key]
		if !ok {
			m[key] = val
			return
		}
		if arr, ok := existing.([]any); ok {
			m[key] = append(arr, val)
			return
		}
		m[key] = []any{existing, val}
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			m := map[string]any{}
			for _, a := range t.Attr {
				if a.Name.Local == "href" {
					m["href"] = a.Value
				}
			}
			stack = append(stack, m)
			text.Reset()
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			if len(stack) == 0 {
				continue
			}
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if s := strings.Join(strings.Fields(text.String()), " "); s != "" {
				if _, ok := cur["#text"]; !ok {
					cur["#text"] = s
				}
			}
			text.Reset()
			if len(stack) == 0 {
				root = map[string]any{t.Name.Local: cur}
				continue
			}
			parent := stack[len(stack)-1]
			// A leaf element (<title>x</title>) is a string, not a map: keeping
			// {"#text": "x"} would make every RSS field an object and force
			// items_path gymnastics on the operator.
			var val any = cur
			if len(cur) == 1 {
				if txt, ok := cur["#text"]; ok {
					val = txt
				}
			}
			appendValue(parent, t.Name.Local, val)
		}
	}
	if root == nil {
		return nil, errors.New("extract: parse xml: empty document")
	}
	return root, nil
}

// ---------------------------------------------------------------------------
// CSV / XLSX
// ---------------------------------------------------------------------------

func csvItems(page Page, cfg Config) ([]Item, error) {
	r := csv.NewReader(bytes.NewReader(page.Body))
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true
	if cfg.Delimiter != "" && cfg.Delimiter != "," {
		r.Comma = []rune(cfg.Delimiter)[0]
	}
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("extract: parse csv: %w", err)
	}
	return tableItems(rows, cfg, page.URL)
}

func xlsxItems(page Page, cfg Config) ([]Item, error) {
	f, err := excelize.OpenReader(bytes.NewReader(page.Body))
	if err != nil {
		return nil, fmt.Errorf("extract: parse xlsx: %w", err)
	}
	defer f.Close()
	sheet := cfg.Sheet
	if sheet == "" {
		sheets := f.GetSheetList()
		if len(sheets) == 0 {
			return nil, ErrNoItems
		}
		sheet = sheets[0]
	}
	rows, err := f.GetRows(sheet)
	if err != nil {
		return nil, fmt.Errorf("extract: read sheet %q: %w", sheet, err)
	}
	return tableItems(rows, cfg, page.URL)
}

// tableItems maps header-named columns onto fields. A row with every mapped
// field empty is skipped rather than stored as a blank record.
func tableItems(rows [][]string, cfg Config, base string) ([]Item, error) {
	if len(rows) == 0 {
		return nil, ErrNoItems
	}
	hasHeader := true
	if cfg.HasHeader != nil {
		hasHeader = *cfg.HasHeader
	}
	header := rows[0]
	body := rows[1:]
	if !hasHeader {
		body = rows
		header = make([]string, 0)
		for i := range rows[0] {
			header = append(header, "column_"+strconv.Itoa(i+1))
		}
	}
	index := map[string]int{}
	for i, h := range header {
		index[strings.ToLower(strings.TrimSpace(h))] = i
	}
	items := make([]Item, 0, len(body))
	for n, row := range body {
		it := Item{Fields: map[string]string{}, SourceURL: base, Raw: map[string]any{"row": n + 1}}
		empty := true
		for _, f := range cfg.Fields {
			col := f.Column
			if col == "" {
				col = f.Path
			}
			if col == "" {
				col = f.Name
			}
			val := ""
			if i, ok := index[strings.ToLower(strings.TrimSpace(col))]; ok && i < len(row) {
				val = strings.Join(strings.Fields(row[i]), " ")
			}
			if val != "" {
				empty = false
			}
			it.Fields[f.Name] = val
		}
		if empty {
			continue
		}
		finishItem(&it, cfg, base)
		items = append(items, it)
	}
	if len(items) == 0 {
		return nil, ErrNoItems
	}
	return items, nil
}

// ---------------------------------------------------------------------------
// PDF (text layer via the existing sidecar)
// ---------------------------------------------------------------------------

// pdfItems turns one PDF into one record: its text and a title from the first
// meaningful line. Extraction of structured fields from prose is a different
// problem (and one the tender pipeline already solves for notices).
func pdfItems(page Page, cfg Config) ([]Item, error) {
	text := string(page.Body)
	lines := strings.Split(text, "\n")
	var title string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if len(l) >= 8 {
			title = l
			break
		}
	}
	if strings.TrimSpace(text) == "" {
		return nil, ErrNoItems
	}
	it := Item{
		Fields:    map[string]string{"text": strings.TrimSpace(text), "title": title},
		SourceURL: page.URL,
		Title:     truncate(title, 300),
	}
	finishItem(&it, cfg, page.URL)
	return []Item{it}, nil
}

// ---------------------------------------------------------------------------
// shared
// ---------------------------------------------------------------------------

// finishItem applies identity and title defaults, so every adapter agrees about
// what makes a record addressable.
func finishItem(it *Item, cfg Config, base string) {
	if it.CanonicalURL == "" {
		if cfg.CanonicalField != "" {
			it.CanonicalURL = toAbsolute(base, it.Fields[cfg.CanonicalField])
		}
	}
	if it.CanonicalURL == "" {
		// A hash-stable synthetic URL keeps identity working for feeds that have
		// no per-record link; without it, every row would collide on base.
		it.CanonicalURL = base
	}
	if it.CanonicalURL == base && len(it.Fields) > 0 {
		// Distinguish records that share a page by their own id when they have
		// one; otherwise the unique index would reject the second row.
		if id := it.Fields[cfg.IDField]; cfg.IDField != "" && id != "" {
			it.CanonicalURL = base + "#" + id
		} else if t := it.Fields[cfg.TitleField]; t != "" {
			it.CanonicalURL = base + "#" + slugish(t)
		}
	}
	if it.ExternalID == "" && cfg.IDField != "" {
		it.ExternalID = strings.TrimSpace(it.Fields[cfg.IDField])
	}
	if it.Title == "" {
		it.Title = truncate(strings.TrimSpace(it.Fields[cfg.TitleField]), 300)
	}
	if it.SourceURL == "" {
		it.SourceURL = base
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.TrimSpace(s[:n])
}

func slugish(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 60 {
		out = out[:60]
	}
	if out == "" {
		return "record"
	}
	return out
}
