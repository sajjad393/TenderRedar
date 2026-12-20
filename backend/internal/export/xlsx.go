package export

import (
	"bytes"
	"fmt"
	"sort"

	"github.com/xuri/excelize/v2"
)

// XLSX renders the dataset as a workbook: a header row that stays visible while
// scrolling, sized columns, and the same column order as CSV so the two exports
// of one dataset can be compared line by line.
func XLSX(d Dataset) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()
	const sheet = "Records"
	index, err := f.NewSheet(sheet)
	if err != nil {
		return nil, err
	}
	f.SetActiveSheet(index)
	if err := f.DeleteSheet("Sheet1"); err != nil {
		return nil, err
	}

	fieldCols := append([]string{}, d.Columns...)
	sort.Strings(fieldCols)
	header := append([]string{"#", "Title", "Category"}, fieldCols...)
	header = append(header, "Source URL", "First seen", "Last seen")
	for i, h := range header {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		if err := f.SetCellValue(sheet, cell, h); err != nil {
			return nil, err
		}
	}

	for r, row := range d.Rows {
		values := []any{row.Number, firstNonEmptyStr(row.Title, row.Fields["title"]), row.Category}
		for _, c := range fieldCols {
			values = append(values, row.Fields[c])
		}
		values = append(values, row.SourceURL, row.FirstSeen.Format("2006-01-02 15:04"), row.LastSeen.Format("2006-01-02 15:04"))
		for i, v := range values {
			cell, _ := excelize.CoordinatesToCellName(i+1, r+2)
			if err := f.SetCellValue(sheet, cell, v); err != nil {
				return nil, err
			}
		}
	}

	// Freeze the header and size the columns to their content, capped so one
	// long URL cannot make the sheet unreadable.
	if err := f.SetPanes(sheet, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"}); err != nil {
		return nil, err
	}
	for i, h := range header {
		col, _ := excelize.ColumnNumberToName(i + 1)
		width := float64(len(h) + 2)
		if width < 10 {
			width = 10
		}
		if width > 48 {
			width = 48
		}
		if err := f.SetColWidth(sheet, col, col, width); err != nil {
			return nil, err
		}
	}

	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ContentType is what the download route should send.
func ContentType(format string) string {
	switch format {
	case "pdf":
		return "application/pdf"
	case "csv":
		return "text/csv; charset=utf-8"
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	default:
		return "application/octet-stream"
	}
}

// Extension is the file suffix a browser will save.
func Extension(format string) string {
	switch format {
	case "pdf", "csv", "xlsx":
		return format
	default:
		return "bin"
	}
}

// Generate renders a dataset in the requested format.
func Generate(format string, d Dataset) ([]byte, error) {
	switch format {
	case "pdf":
		return PDF(d)
	case "csv":
		return CSV(d)
	case "xlsx":
		return XLSX(d)
	default:
		return nil, fmt.Errorf("export: unknown format %q", format)
	}
}
