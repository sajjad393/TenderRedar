package documents

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHTTPOCRSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/extract" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/pdf" {
			t.Errorf("content-type = %q", ct)
		}
		_, _ = w.Write([]byte(`{"text":"Closing Date: 18/12/2026 11:00 AM","pages":1,"engine":"tesseract","chars":35}`))
	}))
	defer srv.Close()

	res, err := NewHTTPOCR(srv.URL, 5*time.Second).Extract(context.Background(), []byte("%PDF-1.4"))
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if res.Engine != "tesseract" || res.Pages != 1 {
		t.Fatalf("unexpected result %+v", res)
	}
	if res.Chars != len([]rune(res.Text)) {
		t.Fatalf("chars should be recomputed from the text: %d", res.Chars)
	}
}

func TestHTTPOCRNeedsRasterIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"text":"","pages":1,"engine":"none","needs_raster":true,"reason":"no pdftoppm"}`))
	}))
	defer srv.Close()

	res, err := NewHTTPOCR(srv.URL, 5*time.Second).Extract(context.Background(), []byte("%PDF-1.4"))
	if !errors.Is(err, ErrOCRUnavailable) {
		t.Fatalf("err = %v, want ErrOCRUnavailable", err)
	}
	if res.NeedsRaster != true {
		t.Fatal("caller needs to know a rasteriser is missing")
	}
}

func TestHTTPOCRServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"reason":"tesseract not installed"}`))
	}))
	defer srv.Close()

	if _, err := NewHTTPOCR(srv.URL, 5*time.Second).Extract(context.Background(), []byte("%PDF-1.4")); !errors.Is(err, ErrOCRUnavailable) {
		t.Fatalf("err = %v, want ErrOCRUnavailable", err)
	}
}

func TestHTTPOCRDisabled(t *testing.T) {
	if _, err := NewHTTPOCR("", 0).Extract(context.Background(), nil); !errors.Is(err, ErrOCRUnavailable) {
		t.Fatalf("err = %v, want ErrOCRUnavailable", err)
	}
	if res, err := (NoopExtractor{}).Extract(context.Background(), nil); !errors.Is(err, ErrOCRUnavailable) || !res.NeedsRaster {
		t.Fatalf("noop extractor must report unavailability, got %+v / %v", res, err)
	}
}
