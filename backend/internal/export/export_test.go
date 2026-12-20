package export

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
)

func sampleDataset(rows int) Dataset {
	cols := []string{"price", "location", "description"}
	ds := Dataset{
		Title:       "Extracted data — Property listings",
		SiteName:    "Example Properties",
		Domain:      "example.pk",
		Filters:     "category=real_estate",
		GeneratedAt: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
		Columns:     cols,
	}
	for i := 0; i < rows; i++ {
		ds.Rows = append(ds.Rows, Row{
			Number:    i + 1,
			Title:     "10 Marla house for sale — DHA Phase 2, Islamabad",
			Category:  "real_estate",
			SourceURL: "https://example.pk/property/dha-phase-2-10-marla-house-100000",
			Fields: map[string]string{
				"price":    "PKR 12,500,000",
				"location": "DHA Phase 2, Islamabad",
				// Long text and typographic characters: the two things that break
				// naive PDF writers.
				"description": strings.Repeat("Corner plot with a 40 ft road, near the park — “ready to move”. ", 6),
			},
			FirstSeen: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
			LastSeen:  time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC),
		})
	}
	return ds
}

func TestPDFMultiPageWithRepeatedHeaders(t *testing.T) {
	body, err := Generate("pdf", sampleDataset(60))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !bytes.HasPrefix(body, []byte("%PDF-1.")) {
		t.Fatalf("not a PDF: %q", body[:8])
	}
	pages := bytes.Count(body, []byte("/Type /Page")) - bytes.Count(body, []byte("/Type /Pages"))
	if pages < 3 {
		t.Fatalf("60 rows with long text should need several pages, got %d", pages)
	}
	// Footers: "Page N of M" on every page, and the byline on the first.
	for i := 1; i <= pages; i++ {
		want := []byte("Page " + itoa(i) + " of " + itoa(pages))
		if !bytes.Contains(body, want) {
			t.Fatalf("missing footer %q (pages=%d)", want, pages)
		}
	}
	if !bytes.Contains(body, []byte("example.pk")) {
		t.Fatal("the byline with the domain is missing")
	}
	// Header row repeated on continuation pages: the column labels appear once
	// per page, so a page torn out of the stack still says what the columns are.
	if n := bytes.Count(body, []byte("(price)")); n < pages {
		t.Fatalf("header row appears %d times for %d pages", n, pages)
	}
	// The em dash and curly quotes must be single WinAnsi bytes, not UTF-8.
	if bytes.Contains(body, []byte("—")) || bytes.Contains(body, []byte("\u201c")) {
		t.Fatal("UTF-8 leaked into a WinAnsi string")
	}
	if !bytes.Contains(body, []byte{0x97}) {
		t.Fatal("expected the em dash as WinAnsi 0x97")
	}
}

func TestPDFEmptyDatasetSaysSo(t *testing.T) {
	ds := sampleDataset(0)
	body, err := Generate("pdf", ds)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !bytes.Contains(body, []byte("No records matched")) {
		t.Fatal("an empty export must say so rather than produce a blank page")
	}
	if !bytes.Contains(body, []byte("Page 1 of 1")) {
		t.Fatal("even an empty export needs a footer")
	}
}

func TestCSVQuotesAndOrdersColumns(t *testing.T) {
	body, err := Generate("csv", sampleDataset(2))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	recs, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(recs) != 3 {
		t.Fatalf("rows = %d, want header + 2", len(recs))
	}
	header := strings.Join(recs[0], ",")
	for _, want := range []string{"number", "title", "category", "price", "location", "source_url"} {
		if !strings.Contains(header, want) {
			t.Errorf("header %q missing %q", header, want)
		}
	}
	if !strings.Contains(recs[1][len(recs[1])-1], "https://example.pk") &&
		!strings.Contains(strings.Join(recs[1], ","), "https://example.pk") {
		t.Errorf("source URL missing from row 1: %v", recs[1])
	}
	// The description contains commas, so it must have been quoted on the way in
	// and read back as one field.
	found := false
	for _, cell := range recs[1] {
		if strings.Contains(cell, "Corner plot with a 40 ft road") {
			found = true
		}
	}
	if !found {
		t.Error("the long description did not survive the round trip")
	}
}

func TestXLSXOpensWithHeaderAndFreeze(t *testing.T) {
	body, err := Generate("xlsx", sampleDataset(3))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("open xlsx: %v", err)
	}
	defer f.Close()

	sheet := f.GetSheetName(0)
	rows, err := f.GetRows(sheet)
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want header + 3", len(rows))
	}
	if rows[0][0] != "#" {
		t.Errorf("first header cell = %q", rows[0][0])
	}
	if rows[2][1] == "" {
		t.Error("title cell is empty")
	}
	// The header row must be frozen, or a 500-row sheet is unreadable. Excel
	// records that in the worksheet XML, so read the package directly.
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("xlsx is not a zip: %v", err)
	}
	frozen := false
	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, "xl/worksheets/sheet") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		raw, _ := io.ReadAll(rc)
		rc.Close()
		if bytes.Contains(raw, []byte(`state="frozen"`)) || bytes.Contains(raw, []byte(`state="freeze"`)) {
			frozen = true
		}
	}
	if !frozen {
		t.Error("no frozen pane in the worksheet XML")
	}
}

func TestContentTypeAndExtension(t *testing.T) {
	cases := map[string]struct{ ct, ext string }{
		"pdf":  {"application/pdf", "pdf"},
		"csv":  {"text/csv; charset=utf-8", "csv"},
		"xlsx": {"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "xlsx"},
	}
	for format, want := range cases {
		if got := ContentType(format); got != want.ct {
			t.Errorf("%s content type = %q", format, got)
		}
		if got := Extension(format); got != want.ext {
			t.Errorf("%s extension = %q", format, got)
		}
	}
	if _, err := Generate("docx", sampleDataset(1)); err == nil {
		t.Fatal("an unsupported format must be an error, not a silent PDF")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
