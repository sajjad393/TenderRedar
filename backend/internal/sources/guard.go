package sources

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrBlockedURL is returned when a URL must not be fetched.
var ErrBlockedURL = errors.New("sources: url blocked by safety policy")

// Guard enforces the SSRF policy: the worker fetches URLs that were extracted
// from scraped HTML, i.e. data an attacker can influence (a portal could
// publish a link to http://169.254.169.254/). Every outbound request therefore
// goes through Resolve() before it is made, and again after each redirect.
type Guard struct {
	// AllowPrivate relaxes the policy for local fixtures in tests only.
	AllowPrivate bool
	// AllowSchemes defaults to http/https.
	AllowSchemes []string
	// MaxRedirects caps redirect chains.
	MaxRedirects int
	Resolver     *net.Resolver
	// LookupTimeout bounds DNS resolution.
	LookupTimeout time.Duration
}

// NewGuard returns the production policy: https/http only, no private ranges,
// max 3 redirects.
func NewGuard() *Guard {
	return &Guard{
		AllowSchemes:  []string{"http", "https"},
		MaxRedirects:  3,
		Resolver:      net.DefaultResolver,
		LookupTimeout: 5 * time.Second,
	}
}

var blockedNetworks = func() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",      // "this host"
		"10.0.0.0/8",     // RFC1918
		"100.64.0.0/10",  // CGNAT
		"127.0.0.0/8",    // loopback
		"169.254.0.0/16", // link-local + cloud metadata
		"172.16.0.0/12",  // RFC1918
		"192.0.0.0/24",   // IETF protocol assignments
		"192.168.0.0/16", // RFC1918
		"198.18.0.0/15",  // benchmarking
		"::1/128",        // IPv6 loopback
		"fc00::/7",       // IPv6 unique local
		"fe80::/10",      // IPv6 link-local
		"ff00::/8",       // IPv6 multicast
		"64:ff9b::/96",   // NAT64
		// NOTE: never add "::ffff:0:0/96" — Go normalises every IPv4 address
		// into the v4-mapped form before comparing, so that prefix (which
		// renders as 0.0.0.0/0) would block the entire IPv4 internet.
	}
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err == nil {
			out = append(out, n)
		}
	}
	return out
}()

// ValidateURL checks scheme, host shape and literal IPs. DNS resolution is
// separate (Resolve) because it can fail transiently and needs its own timeout.
func (g *Guard) ValidateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: unparseable url", ErrBlockedURL)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: missing host", ErrBlockedURL)
	}

	allowed := false
	for _, s := range g.AllowSchemes {
		if strings.EqualFold(u.Scheme, s) {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, fmt.Errorf("%w: scheme %q not allowed", ErrBlockedURL, u.Scheme)
	}

	// Credentials in a URL are a classic way to smuggle a host past a check.
	if u.User != nil {
		return nil, fmt.Errorf("%w: credentials in url", ErrBlockedURL)
	}

	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, fmt.Errorf("%w: localhost", ErrBlockedURL)
	}

	if ip := net.ParseIP(host); ip != nil {
		if err := g.checkIP(ip); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// Resolve validates the URL and checks every resolved address. It is called
// again after redirects to defeat DNS rebinding (a name that resolves to a
// public IP at check time and a private one at request time).
func (g *Guard) Resolve(ctx context.Context, raw string) (*url.URL, []net.IP, error) {
	u, err := g.ValidateURL(raw)
	if err != nil {
		return nil, nil, err
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return u, []net.IP{ip}, nil
	}

	lookupCtx, cancel := context.WithTimeout(ctx, g.LookupTimeout)
	defer cancel()

	ips, err := g.Resolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		return nil, nil, fmt.Errorf("sources: dns lookup %s: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, nil, fmt.Errorf("%w: %s resolved to no addresses", ErrBlockedURL, host)
	}

	out := make([]net.IP, 0, len(ips))
	for _, a := range ips {
		if err := g.checkIP(a.IP); err != nil {
			return nil, nil, err
		}
		out = append(out, a.IP)
	}
	return u, out, nil
}

func (g *Guard) checkIP(ip net.IP) error {
	if g.AllowPrivate {
		return nil
	}
	if ip == nil {
		return fmt.Errorf("%w: nil ip", ErrBlockedURL)
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, n := range blockedNetworks {
		if n.Contains(ip) {
			return fmt.Errorf("%w: %s is in a blocked range (%s)", ErrBlockedURL, ip, n)
		}
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("%w: %s is not a public address", ErrBlockedURL, ip)
	}
	return nil
}

// CheckRedirect is wired into http.Client. It re-runs the full guard on every
// hop and caps the chain length.
func (g *Guard) CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= g.MaxRedirects {
		return fmt.Errorf("%w: too many redirects (%d)", ErrBlockedURL, len(via))
	}
	if _, err := g.ValidateURL(req.URL.String()); err != nil {
		return err
	}
	if _, _, err := g.Resolve(req.Context(), req.URL.String()); err != nil {
		return err
	}
	return nil
}
