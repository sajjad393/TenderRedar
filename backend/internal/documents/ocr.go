package documents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ErrOCRUnavailable means no text could be produced: the sidecar is down, or
// the image needs a rasteriser that is not installed. The caller records
// "unavailable" and the record stays in the review queue rather than being
// published with a guessed deadline.
var ErrOCRUnavailable = errors.New("documents: text extraction unavailable")

// TextResult is what the OCR sidecar returns.
type TextResult struct {
	Text   string `json:"text"`
	Pages  int    `json:"pages"`
	Engine string `json:"engine"` // pdf-text | tesseract | none
	Chars  int    `json:"chars"`
	// NeedsRaster is true when the PDF has no text layer and no OCR engine was
	// available on the sidecar.
	NeedsRaster bool   `json:"needs_raster"`
	Reason      string `json:"reason,omitempty"`
}

// Extractor turns a PDF into text. Implementations must never fabricate text.
type Extractor interface {
	Extract(ctx context.Context, pdf []byte) (TextResult, error)
}

// HTTPOCR talks to the Python sidecar (ocr-worker/worker.py).
type HTTPOCR struct {
	URL     string
	Timeout time.Duration
	Client  *http.Client
}

func NewHTTPOCR(url string, timeout time.Duration) *HTTPOCR {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &HTTPOCR{URL: url, Timeout: timeout, Client: &http.Client{Timeout: timeout}}
}

func (o *HTTPOCR) Extract(ctx context.Context, pdf []byte) (TextResult, error) {
	if o.URL == "" {
		return TextResult{}, ErrOCRUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL+"/extract", bytes.NewReader(pdf))
	if err != nil {
		return TextResult{}, err
	}
	req.Header.Set("Content-Type", "application/pdf")

	resp, err := o.Client.Do(req)
	if err != nil {
		return TextResult{}, fmt.Errorf("%w: %v", ErrOCRUnavailable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var e struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return TextResult{}, fmt.Errorf("%w: sidecar returned %d (%s)", ErrOCRUnavailable, resp.StatusCode, e.Reason)
	}

	var out TextResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return TextResult{}, fmt.Errorf("%w: bad sidecar response: %v", ErrOCRUnavailable, err)
	}
	out.Chars = len([]rune(out.Text))
	if out.NeedsRaster && out.Text == "" {
		// Carry the sidecar's explanation through: "image-only PDF and no OCR
		// engine installed" is the difference between a bug and a deployment gap.
		reason := out.Reason
		if reason == "" {
			reason = "no text layer and no OCR engine"
		}
		return out, fmt.Errorf("%w: %s", ErrOCRUnavailable, reason)
	}
	return out, nil
}

// NoopExtractor is used when OCR is disabled by configuration. It reports
// "not available" rather than pretending a document was read.
type NoopExtractor struct{}

func (NoopExtractor) Extract(context.Context, []byte) (TextResult, error) {
	return TextResult{Engine: "none", NeedsRaster: true, Reason: "ocr disabled"}, ErrOCRUnavailable
}
