package extract

import exp "github.com/tenderradar/backend/internal/export"

// The exporters live in internal/export so they can be tested without a
// database. These aliases mean callers in this package do not have to care.
type (
	// Dataset is the neutral rendering input.
	Dataset = exp.Dataset
	// Row is one record inside a Dataset.
	Row = exp.Row
)

// GenerateExport renders a dataset in the requested format.
func GenerateExport(format string, d Dataset) ([]byte, error) { return exp.Generate(format, d) }

func contentTypeFor(format string) string { return exp.ContentType(format) }

// ExportExtension is the file suffix for a format.
func ExportExtension(format string) string { return exp.Extension(format) }
