// Package export renders a dataset as a file a person can hand to somebody
// else: PDF, CSV or XLSX.
//
// There is no PDF library in this project, and the request says not to add a
// second export system — so this is the first one, written against the PDF
// specification directly with the base-14 fonts. That keeps the dependency
// list unchanged, produces a file that opens everywhere, and leaves the layout
// (page breaks, repeated headers, column fitting, long text) under our control
// rather than a library's.
package export

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Dataset is the neutral shape every exporter renders. It is built from
// web_records by the caller, so exporters never touch the database.
type Dataset struct {
	Title       string
	SiteName    string
	Domain      string
	Filters     string
	GeneratedAt time.Time
	// Columns are the record's own field names, in the order the caller wants
	// them shown. Rows carry a map, so a missing key renders as "—".
	Columns []string
	Rows    []Row
}

// Row is one record.
type Row struct {
	Number    int
	Title     string
	Category  string
	SourceURL string
	Fields    map[string]string
	FirstSeen time.Time
	LastSeen  time.Time
}

// Empty reports whether there is nothing to export.
func (d Dataset) Empty() bool { return len(d.Rows) == 0 }

// ---------------------------------------------------------------------------
// PDF layout constants (A4 portrait, 72 dpi units)
// ---------------------------------------------------------------------------

const (
	pageWidth   = 595.28
	pageHeight  = 841.89
	margin      = 36.0
	bodyFont    = 8.5
	headFont    = 8.5
	titleFont   = 16.0
	metaFont    = 8.0
	lineLeading = 1.25
	cellPad     = 3.0
	minColWidth = 38.0
)

// PDF renders the dataset. The layout is: a header block on page one (who, what,
// when, how many), then a table whose header row repeats on every page, with
// long values wrapped rather than clipped and every row numbered so a printed
// page can be referred to in a meeting.
func PDF(d Dataset) ([]byte, error) {
	if d.GeneratedAt.IsZero() {
		d.GeneratedAt = time.Now()
	}

	cols := buildColumns(d)
	widths := fitWidths(cols, d)
	doc := newPDFDoc()

	// ---- page 1 header block ----
	y := pageHeight - margin
	header := func(w *pageWriter) {
		w.text(margin, y-12, titleFont, "F2", truncateRunes(d.heading(), 90))
		y -= 26
		meta := d.metaLines()
		for _, line := range meta {
			w.text(margin, y, metaFont, "F1", line)
			y -= 11
		}
		y -= 6
	}

	w := doc.newPage(header)
	// tableHeader draws the column titles and leaves y below them. A continuation
	// page must first put y back at the top: without this, page 2 restarts where
	// page 1 finished and every subsequent row forces its own page.
	tableHeader := func(w *pageWriter) {
		w.setFill(0.93, 0.94, 0.96)
		w.rect(margin, y-headFont*lineLeading-cellPad/2, tableWidth(widths), headFont*lineLeading+cellPad)
		w.setFill(0, 0, 0)
		x := margin
		for i, c := range cols {
			// Fit the label to its column: an unclamped header ("Source") runs
			// into the next one ("Collected") and the two read as one word.
			label := fitLabel(truncateRunes(c.Header, 40), widths[i]-cellPad, headFont)
			w.text(x+cellPad/2, y-headFont, headFont, "F2", label)
			x += widths[i]
		}
		y -= headFont*lineLeading + cellPad
		w.rule(margin, y+2, margin+tableWidth(widths), y+2)
	}

	startTablePage := func() *pageWriter {
		// Continuation page: full top margin, no title block, header row repeated.
		y = pageHeight - margin - 6
		pg := doc.newPage(nil)
		tableHeader(pg)
		return pg
	}

	if d.Empty() {
		w.text(margin, y-14, bodyFont, "F1", "No records matched this export.")
		y -= 28
	} else {
		tableHeader(w)
		for _, row := range d.Rows {
			cells := make([]string, len(cols))
			for i, c := range cols {
				cells[i] = c.Value(row)
			}
			lines := wrapCells(cells, widths)

			// Page break: repeat the header so a page torn out of the stack is
			// still readable.
			if y-(float64(lines)*bodyFont*lineLeading)-cellPad < margin+24 {
				w = startTablePage()
			}
			x := margin
			for i := range cells {
				parts := wrapped(cells[i], widths[i], bodyFont)
				for l, part := range parts {
					w.text(x+cellPad/2, y-bodyFont-(float64(l)*bodyFont*lineLeading), bodyFont, "F1", part)
				}
				x += widths[i]
			}
			y -= float64(lines)*bodyFont*lineLeading + cellPad
			w.rule(margin, y+3, margin+tableWidth(widths), y+3)
		}
	}

	w.footer(d.pageFooter())
	return doc.bytes()
}

// column is one table column: a header plus a way to read a row's value.
type column struct {
	Header string
	Value  func(Row) string
}

func buildColumns(d Dataset) []column {
	cols := []column{
		{Header: "#", Value: func(r Row) string { return fmt.Sprintf("%d", r.Number) }},
		{Header: "Title", Value: func(r Row) string {
			if strings.TrimSpace(r.Title) != "" {
				return r.Title
			}
			return r.Fields["title"]
		}},
		{Header: "Category", Value: func(r Row) string { return r.Category }},
	}
	seen := map[string]bool{"#": true, "Title": true, "Category": true}
	for _, name := range d.Columns {
		if seen[name] || name == "title" {
			continue
		}
		seen[name] = true
		n := name
		cols = append(cols, column{Header: n, Value: func(r Row) string {
			if v, ok := r.Fields[n]; ok && strings.TrimSpace(v) != "" {
				return v
			}
			// A missing value is shown as a dash, never as blank: "not
			// published" and "we failed to read it" must not look identical to
			// a reader, and both must look different from an empty string.
			return "—"
		}})
	}
	cols = append(cols,
		column{Header: "Source", Value: func(r Row) string { return r.SourceURL }},
		column{Header: "Collected", Value: func(r Row) string {
			if r.FirstSeen.IsZero() {
				return "—"
			}
			return r.FirstSeen.Format("2006-01-02 15:04")
		}},
	)
	return cols
}

// fitWidths distributes the page width across columns, giving wide columns to
// short values and clamping so no single column eats the page.
func fitWidths(cols []column, d Dataset) []float64 {
	avail := pageWidth - 2*margin
	weights := make([]float64, len(cols))
	floors := make([]float64, len(cols))
	for i, c := range cols {
		maxLen := float64(len(c.Header))
		// floor is the width below which a cell value has to be split
		// mid-token. A date column that wraps "2026-12-19" onto three lines is
		// worse than a URL column that wraps at a slash, so short tokens get a
		// width they cannot be broken under.
		floor := minColWidth
		for _, r := range d.Rows {
			v := c.Value(r)
			if l := float64(len(v)); l > maxLen {
				maxLen = l
			}
			for _, tok := range strings.FieldsFunc(v, func(r rune) bool { return r == ' ' || r == '/' || r == ',' }) {
				if w := textWidth(tok, bodyFont) + cellPad; w > floor && len(tok) <= 20 {
					floor = w
				}
			}
			if maxLen > 60 {
				break
			}
		}
		if maxLen > 60 {
			maxLen = 60
		}
		if maxLen < 6 {
			maxLen = 6
		}
		weights[i] = maxLen
		if floor > avail/3 {
			floor = avail / 3
		}
		floors[i] = floor
	}
	total := 0.0
	for _, w := range weights {
		total += w
	}
	widths := make([]float64, len(cols))
	for i, w := range weights {
		widths[i] = avail * w / total
		if widths[i] < floors[i] {
			widths[i] = floors[i]
		}
	}
	// Take back whatever the floors added, only from columns that are still
	// above their own floor, so the table always fits the printable width.
	for pass := 0; pass < 4; pass++ {
		over := tableWidth(widths) - avail
		if over <= 0 {
			break
		}
		slack := 0.0
		for i := range widths {
			if d := widths[i] - floors[i]; d > 0 {
				slack += d
			}
		}
		if slack <= 0 {
			scale := avail / tableWidth(widths)
			for i := range widths {
				widths[i] *= scale
			}
			break
		}
		for i := range widths {
			if d := widths[i] - floors[i]; d > 0 {
				widths[i] -= over * d / slack
			}
		}
	}
	return widths
}

func tableWidth(widths []float64) float64 {
	sum := 0.0
	for _, w := range widths {
		sum += w
	}
	return sum
}

// wrapCells returns, for each column, how many lines its value needs.
func wrapCells(cells []string, widths []float64) int {
	max := 1
	for i, c := range cells {
		if n := len(wrapped(c, widths[i], bodyFont)); n > max {
			max = n
		}
	}
	return max
}

// wrapped breaks a value into lines that fit a column, honouring words and
// splitting words that are longer than the column (URLs, references).
func wrapped(s string, width, size float64) []string {
	usable := width - cellPad
	if usable < 12 {
		usable = 12
	}
	var lines []string
	for _, para := range strings.Split(s, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			lines = append(lines, "")
			continue
		}
		cur := ""
		for _, w := range words {
			// A single word longer than the line: hard-split it.
			for textWidth(w, size) > usable {
				cut := int(float64(len(w)) * usable / textWidth(w, size))
				if cut < 1 {
					cut = 1
				}
				if cut >= len(w) {
					break
				}
				if cur != "" {
					lines = append(lines, cur)
					cur = ""
				}
				lines = append(lines, w[:cut])
				w = w[cut:]
			}
			candidate := w
			if cur != "" {
				candidate = cur + " " + w
			}
			if textWidth(candidate, size) <= usable {
				cur = candidate
				continue
			}
			lines = append(lines, cur)
			cur = w
		}
		if cur != "" {
			lines = append(lines, cur)
		}
	}
	if len(lines) == 0 {
		lines = []string{""}
	}
	// Cap the height of one row so a pathological value cannot dominate a page.
	if len(lines) > 12 {
		lines = lines[:12]
		lines[11] = strings.TrimSpace(lines[11]) + " …"
	}
	return lines
}

// textWidth approximates Helvetica's advance widths. It is an approximation by
// design: exact metrics would mean embedding an AFM table for a handful of
// columns, and being a point or two out costs nothing here.
func textWidth(s string, size float64) float64 {
	sum := 0.0
	for _, r := range s {
		switch {
		case r == ' ':
			sum += 0.278
		case strings.ContainsRune("iljft',.:;|![]", r):
			sum += 0.29
		case r >= 'A' && r <= 'Z':
			sum += 0.68
		case r >= '0' && r <= '9':
			sum += 0.556
		case r >= 'a' && r <= 'z':
			sum += 0.52
		default:
			sum += 0.56
		}
	}
	return sum * size
}

// fitLabel shortens a header so it fits its column on one line, ending in an
// ellipsis when anything was dropped.
func fitLabel(s string, width, size float64) string {
	if textWidth(s, size) <= width {
		return s
	}
	r := []rune(s)
	for len(r) > 1 && textWidth(string(r)+"…", size) > width {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (d Dataset) heading() string {
	if strings.TrimSpace(d.Title) != "" {
		return d.Title
	}
	if d.SiteName != "" {
		return "Extracted data — " + d.SiteName
	}
	return "Extracted data"
}

func (d Dataset) metaLines() []string {
	var out []string
	if d.SiteName != "" {
		line := "Source: " + d.SiteName
		if d.Domain != "" {
			line += " (" + d.Domain + ")"
		}
		out = append(out, line)
	}
	out = append(out, "Exported: "+d.GeneratedAt.Format("2 January 2006, 15:04 MST"))
	out = append(out, fmt.Sprintf("Records: %d", len(d.Rows)))
	if d.Filters != "" {
		out = append(out, "Filters: "+d.Filters)
	}
	out = append(out, "Collected by TenderRadar — every record links back to its source page.")
	return out
}

func (d Dataset) pageFooter() string {
	where := d.Domain
	if where == "" {
		where = d.SiteName
	}
	return fmt.Sprintf("TenderRadar · %s · %s", where, d.GeneratedAt.Format("2006-01-02"))
}

// ---------------------------------------------------------------------------
// Minimal PDF writer
// ---------------------------------------------------------------------------

type pdfDoc struct {
	pages []*pageWriter
}

func newPDFDoc() *pdfDoc { return &pdfDoc{} }

func (d *pdfDoc) newPage(header func(*pageWriter)) *pageWriter {
	p := &pageWriter{doc: d}
	d.pages = append(d.pages, p)
	if header != nil {
		header(p)
	}
	return p
}

type pageWriter struct {
	doc     *pdfDoc
	content bytes.Buffer
	notes   []string
}

func (p *pageWriter) text(x, y, size float64, font, s string) {
	if strings.TrimSpace(s) == "" {
		return
	}
	fmt.Fprintf(&p.content, "BT /%s %.2f Tf 1 0 0 1 %.2f %.2f Tm (%s) Tj ET\n",
		font, size, x, y, escapePDF(s))
}

func (p *pageWriter) rule(x1, y1, x2, y2 float64) {
	fmt.Fprintf(&p.content, "0.4 w 0.80 0.82 0.86 RG %.2f %.2f m %.2f %.2f l S\n", x1, y1, x2, y2)
}

func (p *pageWriter) setFill(r, g, b float64) {
	fmt.Fprintf(&p.content, "%.2f %.2f %.2f rg\n", r, g, b)
}

func (p *pageWriter) rect(x, y, w, h float64) {
	fmt.Fprintf(&p.content, "%.2f %.2f %.2f %.2f re f\n", x, y, w, h)
}

// footer draws the page number, which needs to know how many pages there are —
// so it is called after the document is complete, from bytes().
func (p *pageWriter) footer(_ string) { p.notes = append(p.notes, "footer") }

// winAnsi maps the typographic characters that appear in real page titles onto
// their WinAnsi code points, so a headline with a curly apostrophe or an em dash
// is not silently mangled in the export.
var winAnsi = map[rune]byte{
	'\u2018': 0x91, '\u2019': 0x92, '\u201C': 0x93, '\u201D': 0x94,
	'\u2013': 0x96, '\u2014': 0x97, '\u2026': 0x85, '\u00B7': 0xB7,
	'\u2022': 0x95, '\u20AC': 0x80, '\u2122': 0x99,
}

// escapePDF escapes the three characters that end a PDF string early and drops
// anything outside WinAnsi, which the base-14 fonts cannot render.
func escapePDF(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '(':
			b.WriteString(`\(`)
		case ')':
			b.WriteString(`\)`)
		case '\n', '\r':
			b.WriteString(" ")
		default:
			if r < 32 {
				continue
			}
			if mapped, ok := winAnsi[r]; ok {
				b.WriteByte(mapped)
				continue
			}
			if r < 0x20 {
				b.WriteByte(' ')
				continue
			}
			if r > 255 {
				// The base-14 fonts are WinAnsi; anything else would render as a
				// box. A question mark is honest about the loss.
				b.WriteByte('?')
				continue
			}
			// 0xA0–0xFF are identical in WinAnsi and Latin-1, but they must be
			// written as *bytes*: writing the rune would emit UTF-8 ("£" →
			// 0xC2 0xA3) and the reader would show "Â£".
			b.WriteByte(byte(r))
		}
	}
	return b.String()
}

// bytes assembles the file: catalog, pages tree, one content stream per page,
// two fonts, and an xref table. The footer is added here because a page cannot
// know the total until the last one exists.
func (d *pdfDoc) bytes() ([]byte, error) {
	if len(d.pages) == 0 {
		return nil, fmt.Errorf("export: no pages")
	}
	total := len(d.pages)
	for i, p := range d.pages {
		label := fmt.Sprintf("Page %d of %d", i+1, total)
		p.text(pageWidth-margin-textWidth(label, metaFont), margin-10, metaFont, "F1", label)
	}

	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")

	offsets := map[int]int{}
	obj := func(num int, body string) {
		offsets[num] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", num, body)
	}

	// Object numbering: 1 catalog, 2 pages, 3 font F1, 4 font F2,
	// then per page: 5+i*2 page, 6+i*2 content.
	firstPage := 5
	kids := make([]string, 0, total)
	for i := range d.pages {
		kids = append(kids, fmt.Sprintf("%d 0 R", firstPage+i*2))
	}
	obj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	obj(2, fmt.Sprintf("<< /Type /Pages /Count %d /Kids [%s] /MediaBox [0 0 %.2f %.2f] >>",
		total, strings.Join(kids, " "), pageWidth, pageHeight))
	obj(3, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	obj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")

	for i, p := range d.pages {
		pageNum := firstPage + i*2
		contentNum := pageNum + 1
		obj(pageNum, fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>",
			pageWidth, pageHeight, contentNum))
		stream := p.content.String()
		offsets[contentNum] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n", contentNum, len(stream), stream)
	}

	// xref
	xrefPos := out.Len()
	maxObj := 4 + total*2
	fmt.Fprintf(&out, "xref\n0 %d\n", maxObj+1)
	out.WriteString("0000000000 65535 f \n")
	for n := 1; n <= maxObj; n++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[n])
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", maxObj+1, xrefPos)
	return out.Bytes(), nil
}

// ---------------------------------------------------------------------------
// CSV
// ---------------------------------------------------------------------------

// CSV renders the same dataset as a spreadsheet-friendly file. Columns are the
// record fields (sorted for determinism) plus the record's own metadata, so two
// exports of the same dataset always line up.
func CSV(d Dataset) ([]byte, error) {
	var b bytes.Buffer
	header := []string{"number", "title", "category"}
	fieldCols := append([]string{}, d.Columns...)
	sort.Strings(fieldCols)
	header = append(header, fieldCols...)
	header = append(header, "source_url", "first_seen", "last_seen")

	writeRow := func(vals []string) {
		for i, v := range vals {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(csvField(v))
		}
		b.WriteByte('\n')
	}
	writeRow(header)
	for _, r := range d.Rows {
		vals := []string{fmt.Sprintf("%d", r.Number), firstNonEmptyStr(r.Title, r.Fields["title"]), r.Category}
		for _, c := range fieldCols {
			vals = append(vals, r.Fields[c])
		}
		vals = append(vals, r.SourceURL, r.FirstSeen.Format(time.RFC3339), r.LastSeen.Format(time.RFC3339))
		writeRow(vals)
	}
	return b.Bytes(), nil
}

func csvField(s string) string {
	if strings.ContainsAny(s, ",\"\n\r") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
