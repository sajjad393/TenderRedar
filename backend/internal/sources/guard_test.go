package sources

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestGuardBlocksDangerousURLs(t *testing.T) {
	g := NewGuard()
	blocked := []string{
		"file:///etc/passwd",
		"ftp://example.com/x",
		"javascript:alert(1)",
		"gopher://example.com",
		"http://localhost/admin",
		"http://127.0.0.1/",
		"http://127.1.2.3:8080/",
		"http://169.254.169.254/latest/meta-data/", // AWS/GCP metadata
		"http://10.0.0.5/internal",
		"http://192.168.1.1/",
		"http://172.16.5.4/",
		"http://[::1]/",
		"http://[fe80::1]/",
		"http://user:pass@example.com/", // credential smuggling
		"http://0.0.0.0/",
	}
	for _, raw := range blocked {
		if _, err := g.ValidateURL(raw); !errors.Is(err, ErrBlockedURL) {
			t.Errorf("ValidateURL(%q) err = %v, want ErrBlockedURL", raw, err)
		}
	}
}

func TestGuardAllowsPublicURLs(t *testing.T) {
	g := NewGuard()
	ok := []string{
		"https://epads.gov.pk/opportunities/federal/procurements/25175",
		"http://epms.ppra.gov.pk/public/tenders/active-tenders?page=2",
		"https://www.cda.gov.pk/tenders",
	}
	for _, raw := range ok {
		if _, err := g.ValidateURL(raw); err != nil {
			t.Errorf("ValidateURL(%q) = %v, want nil", raw, err)
		}
	}
}

func TestGuardIPRanges(t *testing.T) {
	g := NewGuard()
	bad := []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "192.168.0.1", "::1", "fc00::1", "fe80::1", "224.0.0.1"}
	for _, s := range bad {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatalf("parse %s: %v", s, err)
		}
		if err := g.checkIP(addr.AsSlice()); err == nil {
			t.Errorf("checkIP(%s) allowed a non-public address", s)
		}
	}
	good := []string{"8.8.8.8", "1.1.1.1", "103.255.4.20"}
	for _, s := range good {
		addr, _ := netip.ParseAddr(s)
		if err := g.checkIP(addr.AsSlice()); err != nil {
			t.Errorf("checkIP(%s) = %v, want nil", s, err)
		}
	}
}

func TestGuardResolveBlocksMetadataHostname(t *testing.T) {
	// A literal metadata IP must be refused before any request is attempted.
	g := NewGuard()
	if _, _, err := g.Resolve(context.Background(), "http://169.254.169.254/"); !errors.Is(err, ErrBlockedURL) {
		t.Fatalf("err = %v, want ErrBlockedURL", err)
	}
}
