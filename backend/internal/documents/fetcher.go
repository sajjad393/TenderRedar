package documents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/tenderradar/backend/internal/sources"
)

// ErrUnsupportedDocument means the file is not something we are willing to
// store: an archive, an executable, a video, or an unknown binary.
var ErrUnsupportedDocument = errors.New("documents: unsupported document type")

// Allowed document types. "image/*" is allowed because several Pakistani
// portals publish a JPEG of the notice instead of a PDF.
var allowedMIME = map[string]bool{
	"application/pdf": true,
	"text/html":       true,
	"text/plain":      true,
	"image/jpeg":      true,
	"image/png":       true,
	"image/tiff":      true,
}

// Doc is a fetched, hashed document ready for storage.
type Doc struct {
	URL         string
	ContentType string
	Bytes       []byte
	SHA256      string
	Size        int64
}

// Getter is the part of *sources.Client the fetcher needs. Keeping it an
// interface means tests can supply documents without opening a socket, while
// production always goes through the guarded client (robots + SSRF + rate
// limits apply to file URLs exactly as they do to listing pages).
type Getter interface {
	Get(ctx context.Context, rawURL string) (*sources.Response, error)
}

// Fetcher downloads documents through the same guarded client the connectors
// use, so robots, SSRF protection and rate limits apply to file URLs too.
type Fetcher struct {
	Client Getter
}

// Fetch downloads one document and refuses anything outside the allowlist.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (Doc, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return Doc{}, fmt.Errorf("documents: bad url %q: %w", rawURL, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return Doc{}, fmt.Errorf("%w: scheme %q", ErrUnsupportedDocument, parsed.Scheme)
	}

	resp, err := f.Client.Get(ctx, rawURL)
	if err != nil {
		return Doc{}, err
	}

	ct := normaliseMIME(resp.ContentType)
	// Some portals serve PDFs as application/octet-stream; trust the extension
	// only when the server is vague.
	if ct == "" || ct == "application/octet-stream" {
		ct = mimeFromExtension(parsed.Path)
	}
	if !allowedMIME[ct] {
		return Doc{}, fmt.Errorf("%w: %s (%s)", ErrUnsupportedDocument, ct, rawURL)
	}

	sum := sha256.Sum256(resp.Body)
	return Doc{
		URL:         rawURL,
		ContentType: ct,
		Bytes:       resp.Body,
		SHA256:      hex.EncodeToString(sum[:]),
		Size:        int64(len(resp.Body)),
	}, nil
}

func normaliseMIME(v string) string {
	if i := strings.Index(v, ";"); i >= 0 {
		v = v[:i]
	}
	return strings.ToLower(strings.TrimSpace(v))
}

func mimeFromExtension(p string) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".pdf":
		return "application/pdf"
	case ".html", ".htm", ".php", ".aspx":
		return "text/html"
	case ".txt":
		return "text/plain"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".tif", ".tiff":
		return "image/tiff"
	default:
		return ""
	}
}

// IsPDF reports whether the bytes should be sent to the OCR sidecar.
func (d Doc) IsPDF() bool { return d.ContentType == "application/pdf" }
