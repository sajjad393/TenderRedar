// Package fixtures holds the bits of the fixture-capture tool that tests also
// need. It exists because the PII scrubber must be verified: a capture tool
// that quietly leaves a procurement officer's mobile number in a git repository
// is worse than no tool at all.
package fixtures

import (
	"fmt"
	"regexp"
	"strings"
)

// Report says what was removed, so a reviewer can see the fixture is not
// carrying someone's contact details.
type Report struct {
	Emails int `json:"emails"`
	Phones int `json:"phones"`
	CNICs  int `json:"cnics"`
}

func (r Report) String() string {
	parts := make([]string, 0, 3)
	if r.Emails > 0 {
		parts = append(parts, fmt.Sprintf("%d emails", r.Emails))
	}
	if r.Phones > 0 {
		parts = append(parts, fmt.Sprintf("%d phones", r.Phones))
	}
	if r.CNICs > 0 {
		parts = append(parts, fmt.Sprintf("%d CNICs", r.CNICs))
	}
	if len(parts) == 0 {
		return "nothing found"
	}
	return strings.Join(parts, ", ")
}

var (
	// Anything that looks like an email address.
	emailRE = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// Pakistani mobile/landline forms: +92 300 1234567, 0300-1234567,
	// 051 1234567, (051) 123-4567.
	phoneRE = regexp.MustCompile(`(?:\+92[\s\-]?|0)(?:\d{2,3})[\s\-]?\d{3}[\s\-]?\d{4}`)
	// CNIC: 61101-1234567-1
	cnicRE = regexp.MustCompile(`\b\d{5}-\d{7}-\d\b`)
)

// ScrubPII replaces personal contact data with inert placeholders.
//
// The placeholders are deliberately inert rather than zero-filled: a numeric
// substitute matches the phone pattern again, which made scrubbing
// non-idempotent and silently rewrote fixtures on every re-capture.
func ScrubPII(in []byte) ([]byte, Report) {
	var rep Report

	out := cnicRE.ReplaceAllFunc(in, func([]byte) []byte {
		rep.CNICs++
		return []byte("[cnic-redacted]")
	})
	out = emailRE.ReplaceAllFunc(out, func([]byte) []byte {
		rep.Emails++
		return []byte("[email-redacted]")
	})
	out = phoneRE.ReplaceAllFunc(out, func([]byte) []byte {
		rep.Phones++
		return []byte("[phone-redacted]")
	})
	return out, rep
}
