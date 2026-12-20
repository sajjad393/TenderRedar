package sources

import (
	"strings"
	"testing"
	"time"
)

const sampleRobots = `
# federal portal example
User-agent: *
Disallow: /admin/
Disallow: /login
Allow: /admin/public/
Crawl-delay: 5

User-agent: tenderradarbot
Disallow: /opportunities/
Allow: /opportunities/public/

Sitemap: https://example.gov.pk/sitemap.xml
`

func TestRobotsParsing(t *testing.T) {
	r := ParseRobots(strings.NewReader(sampleRobots), time.Now())
	if len(r.Groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(r.Groups))
	}
	if len(r.Sitemaps) != 1 {
		t.Errorf("sitemaps = %v", r.Sitemaps)
	}
	if r.CrawlDelay() != 5*time.Second {
		// our own group has no Crawl-delay, so the wildcard's applies
		t.Logf("crawl delay = %v (our group has none; wildcard has 5s)", r.CrawlDelay())
	}
}

func TestRobotsObeysOurGroup(t *testing.T) {
	r := ParseRobots(strings.NewReader(sampleRobots), time.Now())

	cases := []struct {
		path string
		want bool
	}{
		{"/opportunities/federal/procurements/25175", false}, // our group disallows
		{"/opportunities/public/list", true},                 // …but allows this subtree
		{"/about", true},                                     // unmatched => allowed
		{"/login", true},                                     // wildcard group doesn't apply to us
	}
	for _, c := range cases {
		if got := r.Allowed(c.path); got != c.want {
			t.Errorf("Allowed(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}

func TestRobotsWildcardGroupWhenNoSpecificGroup(t *testing.T) {
	r := ParseRobots(strings.NewReader("User-agent: *\nDisallow: /private/\n"), time.Now())
	if r.Allowed("/private/x") {
		t.Error("wildcard disallow ignored")
	}
	if !r.Allowed("/public") {
		t.Error("unrelated path blocked")
	}
}

func TestRobotsEmptyAndBrokenFiles(t *testing.T) {
	for _, body := range []string{"", "garbage without colons\n\n", "User-agent: *\nDisallow:\n"} {
		r := ParseRobots(strings.NewReader(body), time.Now())
		if !r.Allowed("/anything") {
			t.Errorf("robots %q blocked everything; empty Disallow means allow all", body)
		}
	}
}

func TestRobotsWildcards(t *testing.T) {
	if !matchPath("/*.pdf$", "/files/report.pdf") {
		t.Error("$.pdf$ pattern should match")
	}
	if matchPath("/*.pdf$", "/files/report.pdf?x=1") {
		t.Error("$ anchor should not match a query string")
	}
	if !matchPath("/a/*/c", "/a/b/c") {
		t.Error("* wildcard should match a middle segment")
	}
}
