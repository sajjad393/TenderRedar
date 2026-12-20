// Command fixture captures a live portal page into a checked-in fixture.
//
// Why a tool and not "save the page from the browser": a fixture is only useful
// if it is reproducible, scrubbed, and provably the page the parser was tested
// against. This binary records the SHA-256 of the raw response (before
// scrubbing) in a sidecar manifest, so a parser failure can be traced back to
// exactly which bytes of which page produced it.
//
//	go run ./cmd/fixture -source cda
//	go run ./cmd/fixture -source nust -out nust_listing_drift.html
//	go run ./cmd/fixture -from-file /tmp/page.html -source cda -name cda_listing.html
//
// Scrubbing: government listings routinely carry mobile numbers and personal
// email addresses of individual officers. Publishing those in a git repository
// is a privacy problem, so the tool replaces them with stable placeholders and
// reports how many of each it removed. The replacements are deterministic, so a
// re-capture of the same page yields the same fixture.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tenderradar/backend/internal/connectors"
	"github.com/tenderradar/backend/internal/fixtures"
	"github.com/tenderradar/backend/internal/obs"
	"github.com/tenderradar/backend/internal/sources"
)

func main() {
	source := flag.String("source", "", "source code to fetch (cda, nust) — ignored with -from-file")
	url := flag.String("url", "", "listing URL to fetch (defaults to the connector's own)")
	fromFile := flag.String("from-file", "", "capture an already-downloaded file instead of the network")
	name := flag.String("name", "", "output file name (default: <source>_listing.html)")
	out := flag.String("out", "internal/connectors/fixtures", "output directory")
	noScrub := flag.Bool("no-scrub", false, "keep PII (only for a private repro; the manifest records it)")
	flag.Parse()

	if *source == "" && *fromFile == "" {
		fmt.Fprintln(os.Stderr, "need -source or -from-file")
		os.Exit(2)
	}

	// No config.Load(): capturing a page needs a user agent and a polite client,
	// not a database password or a JWT secret. Requiring the full runtime
	// environment made the tool unusable in a bare shell.
	body, origin, err := readBody(*fromFile, *source, *url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "capture: %v\n", err)
		os.Exit(1)
	}

	sum := sha256.Sum256(body)
	rawHash := hex.EncodeToString(sum[:])

	var scrubReport fixtures.Report
	content := body
	if !*noScrub {
		content, scrubReport = fixtures.ScrubPII(body)
	}

	fileName := *name
	if fileName == "" {
		fileName = fmt.Sprintf("%s_listing.html", *source)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir: %v\n", err)
		os.Exit(1)
	}
	htmlPath := filepath.Join(*out, fileName)
	if err := os.WriteFile(htmlPath, content, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write: %v\n", err)
		os.Exit(1)
	}

	manifest := Manifest{
		File:         fileName,
		Source:       *source,
		Origin:       origin,
		CapturedAt:   time.Now().UTC().Format(time.RFC3339),
		RawSHA256:    rawHash,
		RawBytes:     len(body),
		WrittenBytes: len(content),
		Scrubbed:     !*noScrub,
		Scrub:        scrubReport,
	}
	manifestPath := strings.TrimSuffix(htmlPath, ".html") + ".meta.json"
	raw, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(manifestPath, append(raw, '\n'), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write manifest: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("wrote %s (%d bytes) and %s\n", htmlPath, len(content), manifestPath)
	fmt.Printf("  origin      %s\n", origin)
	fmt.Printf("  raw sha256  %s (%d bytes)\n", rawHash, len(body))
	if !*noScrub {
		fmt.Printf("  scrubbed    %s\n", scrubReport.String())
	}
}

// readBody gets the bytes from a file or over the network, using the same
// polite client the worker uses (rate limit, circuit breaker, robots.txt).
func readBody(fromFile, source, url string) ([]byte, string, error) {
	if fromFile != "" {
		body, err := os.ReadFile(fromFile)
		if err != nil {
			return nil, "", err
		}
		return body, "file://" + fromFile, nil
	}

	logger := obs.NewLogger("warn", os.Getenv("ENV"))
	client := sources.NewClient(sources.DefaultPolicy("fixture-tool"), logger)
	target := url
	if target == "" {
		switch source {
		case connectors.CDACode:
			target = connectors.CDAListingURL
		case connectors.NUSTCode:
			target = connectors.NUSTListingURL
		default:
			return nil, "", fmt.Errorf("no default URL for source %q — pass -url", source)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := client.Get(ctx, target)
	if err != nil {
		return nil, "", err
	}
	return resp.Body, target, nil
}

// Manifest is the sidecar that makes a fixture auditable.
type Manifest struct {
	File         string          `json:"file"`
	Source       string          `json:"source"`
	Origin       string          `json:"origin"`
	CapturedAt   string          `json:"captured_at"`
	RawSHA256    string          `json:"raw_sha256"`
	RawBytes     int             `json:"raw_bytes"`
	WrittenBytes int             `json:"written_bytes"`
	Scrubbed     bool            `json:"scrubbed"`
	Scrub        fixtures.Report `json:"scrub"`
}
