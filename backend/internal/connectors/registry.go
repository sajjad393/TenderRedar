package connectors

import (
	"sort"

	"github.com/tenderradar/backend/internal/sources"
)

// Registry returns every implemented connector keyed by tender_sources.code.
// A source that is enabled in the database but missing here is reported by the
// worker as "no connector yet" rather than silently skipped.
func Registry(client *sources.Client) map[string]sources.TenderSource {
	list := []sources.TenderSource{
		NewCDA(client),
		NewNUST(client),
	}
	out := make(map[string]sources.TenderSource, len(list))
	for _, s := range list {
		out[s.Code()] = s
	}
	return out
}

// SupportedCodes is used by the health endpoint and the docs generator.
func SupportedCodes() []string {
	client := (*sources.Client)(nil)
	codes := make([]string, 0, 2)
	for code := range Registry(client) {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}
