package fixtures

import (
	"strings"
	"testing"
)

// TestScrubPIIOnlyTouchesPersonalData pins both halves of the requirement: real
// contact details go, and the page's own content stays usable as a fixture.
func TestScrubPIIOnlyTouchesPersonalData(t *testing.T) {
	in := []byte(`Contact Ali Raza, 0300-1234567 or 051 1234567, ali.raza@cda.gov.pk, ` +
		`CNIC 61101-1234567-1. Website https://www.cda.gov.pk, plot 12-B, ` +
		`tender no. CDA/MP&amp;D/2026/1147.`)

	once, report := ScrubPII(in)
	if report.Emails != 1 || report.Phones != 2 || report.CNICs != 1 {
		t.Fatalf("report = %+v, want 1 email / 2 phones / 1 CNIC", report)
	}
	for _, leak := range []string{"0300-1234567", "051 1234567", "ali.raza@cda.gov.pk", "61101-1234567-1"} {
		if strings.Contains(string(once), leak) {
			t.Errorf("scrubbed output still contains %q", leak)
		}
	}
	// The portal URL, the plot number and the tender reference are not PII; if
	// they disappear the fixture stops representing a real page.
	for _, keep := range []string{"https://www.cda.gov.pk", "plot 12-B", "CDA/MP&amp;D/2026/1147"} {
		if !strings.Contains(string(once), keep) {
			t.Errorf("scrubbing removed %q", keep)
		}
	}

	twice, second := ScrubPII(once)
	if string(twice) != string(once) {
		t.Fatalf("scrubbing is not idempotent:\n once: %s\ntwice: %s", once, twice)
	}
	if second != (Report{}) {
		t.Fatalf("second pass found more PII: %+v", second)
	}
}

// TestReportString keeps the manifest line readable, since it is what a
// reviewer reads before approving a committed capture.
func TestReportString(t *testing.T) {
	cases := []struct {
		in   Report
		want string
	}{
		{Report{}, "nothing found"},
		{Report{Phones: 4}, "4 phones"},
		{Report{Emails: 2, Phones: 2}, "2 emails, 2 phones"},
		{Report{Emails: 1, Phones: 1, CNICs: 1}, "1 emails, 1 phones, 1 CNICs"},
	}
	for _, c := range cases {
		if got := c.in.String(); got != c.want {
			t.Errorf("%+v.String() = %q, want %q", c.in, got, c.want)
		}
	}
}
