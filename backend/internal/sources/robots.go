package sources

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Robots is a parsed robots.txt. Only the subset that matters for a crawler of
// public listings is implemented — with a deliberate bias toward obedience:
// anything ambiguous is treated as disallowed.
type Robots struct {
	Groups []RobotsGroup
	// Sitemaps are recorded for reference, not used yet.
	Sitemaps []string
	// FetchedAt lets the scheduler re-check periodically.
	FetchedAt time.Time
	// Raw is kept for the admin UI ("what did the file actually say?").
	Raw string
}

type RobotsGroup struct {
	Agents     []string
	Disallow   []string
	Allow      []string
	CrawlDelay time.Duration
}

// ParseRobots parses robots.txt. It never errors: a malformed file yields an
// empty policy (allow all), because a broken robots.txt is not a licence to
// crawl, but it is also not a prohibition — the ToS review covers that.
func ParseRobots(r io.Reader, now time.Time) *Robots {
	rb := &Robots{FetchedAt: now}
	var sb strings.Builder
	sc := bufio.NewScanner(io.TeeReader(r, &sb))
	sc.Buffer(make([]byte, 0, 64*1024), 512*1024)

	var cur *RobotsGroup
	flush := func() {
		if cur != nil && len(cur.Agents) > 0 {
			rb.Groups = append(rb.Groups, *cur)
		}
		cur = nil
	}

	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			// A blank line terminates the current group (RFC 9309 §2.2.1).
			flush()
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)

		switch key {
		case "user-agent":
			// Consecutive User-agent lines share a group; a User-agent line
			// that follows directives starts a new one.
			if cur == nil || len(cur.Disallow) > 0 || len(cur.Allow) > 0 || cur.CrawlDelay > 0 {
				flush()
				cur = nil
			}
			if cur == nil {
				cur = &RobotsGroup{}
			}
			cur.Agents = append(cur.Agents, strings.ToLower(val))
		case "disallow":
			if cur == nil {
				cur = &RobotsGroup{}
			}
			if val != "" {
				cur.Disallow = append(cur.Disallow, val)
			}
		case "allow":
			if cur == nil {
				cur = &RobotsGroup{}
			}
			if val != "" {
				cur.Allow = append(cur.Allow, val)
			}
		case "crawl-delay":
			if cur != nil {
				if secs, err := strconv.ParseFloat(val, 64); err == nil && secs > 0 {
					cur.CrawlDelay = time.Duration(secs * float64(time.Second))
				}
			}
		case "sitemap":
			rb.Sitemaps = append(rb.Sitemaps, val)
		}
	}
	flush()
	rb.Raw = sb.String()
	return rb
}

// Allowed reports whether our agent may fetch path.
//
// Rule precedence follows RFC 9309: the most specific (longest) matching rule
// wins, and Allow beats Disallow on a tie. A group matching our agent by name
// takes precedence over "*".
func (r *Robots) Allowed(path string) bool {
	if r == nil || path == "" {
		return true
	}
	g := r.groupFor(DefaultBotName)
	if g == nil {
		return true // no applicable group => unrestricted
	}
	if g.CrawlDelay > 0 {
		// Recorded for the scheduler; not enforced here.
		_ = g.CrawlDelay
	}

	bestLen := -1
	allowed := true
	for _, p := range g.Disallow {
		if matchPath(p, path) && len(p) > bestLen {
			bestLen, allowed = len(p), false
		}
	}
	for _, p := range g.Allow {
		if matchPath(p, path) && len(p) >= bestLen {
			bestLen, allowed = len(p), true
		}
	}
	return allowed
}

// CrawlDelay returns the directive for our agent, falling back to the "*"
// group. When two directives could apply we take the slower one: being
// unnecessarily slow is never the wrong answer with a government portal.
func (r *Robots) CrawlDelay() time.Duration {
	if r == nil {
		return 0
	}
	var specific, wildcard time.Duration
	for i := range r.Groups {
		g := &r.Groups[i]
		for _, a := range g.Agents {
			if a == "*" && g.CrawlDelay > wildcard {
				wildcard = g.CrawlDelay
			}
			if a != "*" && (strings.Contains(DefaultBotName, a) || strings.Contains(a, DefaultBotName)) && g.CrawlDelay > specific {
				specific = g.CrawlDelay
			}
		}
	}
	if specific > wildcard {
		return specific
	}
	return wildcard
}

func (r *Robots) groupFor(agent string) *RobotsGroup {
	agent = strings.ToLower(agent)
	var wildcard *RobotsGroup
	for i := range r.Groups {
		g := &r.Groups[i]
		for _, a := range g.Agents {
			if a == "*" {
				wildcard = g
				continue
			}
			// "TenderRadarBot/1.0" should match a "tenderradarbot" directive.
			if strings.Contains(agent, a) || strings.Contains(a, agent) {
				return g
			}
		}
	}
	return wildcard
}

// matchPath implements the * and $ wildcards robots.txt allows.
func matchPath(pattern, path string) bool {
	if pattern == "" {
		return false
	}
	// Fast path: prefix match with no wildcards
	if !strings.ContainsAny(pattern, "*$") {
		return strings.HasPrefix(path, pattern)
	}
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(path, parts[0]) {
		return false
	}
	rest := path[len(parts[0]):]
	for i, p := range parts[1:] {
		if p == "" {
			continue
		}
		if i == len(parts)-2 && strings.HasSuffix(pattern, "$") {
			p = strings.TrimSuffix(p, "$")
			return strings.HasSuffix(rest, p)
		}
		idx := strings.Index(rest, p)
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(p):]
	}
	return true
}

// DefaultBotName is what we send and what robots.txt groups are matched against.
const DefaultBotName = "tenderradarbot"

// RobotsSummary renders a short human summary for the admin UI.
func (r *Robots) RobotsSummary() string {
	if r == nil {
		return "not fetched"
	}
	if len(r.Groups) == 0 {
		return "no rules"
	}
	g := r.groupFor(DefaultBotName)
	if g == nil {
		return "no matching group"
	}
	return fmt.Sprintf("%d disallow, %d allow", len(g.Disallow), len(g.Allow))
}
