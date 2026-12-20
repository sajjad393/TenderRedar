// Package storage implements the local-filesystem object store used by
// TenderRadar. It is a drop-in replacement for the S3/MinIO layer: same
// content-addressed key scheme, same "presigned URL" ergonomics, zero
// external services.
//
// Layout on disk (STORAGE_ROOT):
//
//	raw/{source_code}/{YYYY}/{MM}/{external_id}/{sha256}.{ext}   -- raw snapshots
//	docs/{public_code}/{version_no}/{sha256}.{ext}               -- tender documents
//	tmp/                                                          -- atomic write staging
//
// Design notes
//   - Content-addressed: identical bytes are stored once. Re-ingesting the same
//     page is a no-op, which is what makes the fetch→parse pipeline idempotent.
//   - Atomic: every write goes to a temp file in the same filesystem, is fsynced,
//     then renamed. A crash never leaves a half-written PDF that a parser or a
//     user can serve.
//   - No path leaves the root: every caller-supplied segment is validated and the
//     final path is checked to be inside the root (protects against ../ traversal
//     from scraped external IDs, which are attacker-influenced data).
//   - Signed URLs: local equivalent of an S3 presigned GET. HMAC-SHA256 over
//     "path|expiry_unix", base64url encoded. The API never serves a document
//     without one, so a leaked path is not a leaked document.
package storage

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrUnsafePath is returned when a path segment or relative path could
	// escape the storage root.
	ErrUnsafePath = errors.New("storage: unsafe path")
	// ErrTooLarge is returned when a payload exceeds the configured maximum.
	ErrTooLarge = errors.New("storage: payload exceeds max size")
	// ErrNotFound is returned when a stored object is missing.
	ErrNotFound = errors.New("storage: object not found")
	// ErrBadSignature is returned when a signed URL is forged or expired.
	ErrBadSignature = errors.New("storage: invalid or expired signature")
)

// safeSegment allows only characters that are safe in a single path segment.
// Scraped external IDs are untrusted input; this is the first line of defence.
var safeSegment = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// Local is a filesystem-backed object store.
type Local struct {
	root     string
	signKey  []byte
	maxBytes int64
}

// PutResult describes a stored object.
type PutResult struct {
	RelPath      string // storage-relative path; persist this in storage_key
	Absolute     string // absolute path on disk (logging only, never in API responses)
	SHA256       string
	Size         int64
	Deduplicated bool // true when the bytes were already present
}

// NewLocal creates the store, ensuring the root and tmp directories exist.
func NewLocal(root string, signKey []byte, maxBytes int64) (*Local, error) {
	if root == "" {
		return nil, errors.New("storage: root is required")
	}
	if len(signKey) < 16 {
		return nil, errors.New("storage: sign key must be at least 16 bytes")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("storage: resolve root: %w", err)
	}
	for _, d := range []string{abs, filepath.Join(abs, "tmp"), filepath.Join(abs, "raw"), filepath.Join(abs, "docs")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, fmt.Errorf("storage: mkdir %s: %w", d, err)
		}
	}
	if maxBytes <= 0 {
		maxBytes = 50 << 20 // 50 MiB default — Pakistani tender PDFs are rarely larger
	}
	return &Local{root: abs, signKey: signKey, maxBytes: maxBytes}, nil
}

// Root returns the absolute storage root (for healthchecks and disk-usage alerts).
func (l *Local) Root() string { return l.root }

// PutRaw stores a raw source snapshot (HTML/JSON/PDF) and returns its
// content-addressed path. Re-fetching identical bytes rewrites nothing.
func (l *Local) PutRaw(sourceCode, externalID string, fetchedAt time.Time, body []byte, contentType string) (PutResult, error) {
	if !safeSegment.MatchString(sourceCode) {
		return PutResult{}, fmt.Errorf("%w: source code %q", ErrUnsafePath, sourceCode)
	}
	if !safeSegment.MatchString(externalID) {
		return PutResult{}, fmt.Errorf("%w: external id %q", ErrUnsafePath, externalID)
	}
	dir := path.Join("raw", sourceCode, fetchedAt.UTC().Format("2006"), fetchedAt.UTC().Format("01"), externalID)
	return l.put(dir, body, contentType)
}

// PutDocument stores a tender document under the canonical tender code and version.
func (l *Local) PutDocument(publicCode string, versionNo int, body []byte, contentType string) (PutResult, error) {
	if !safeSegment.MatchString(publicCode) {
		return PutResult{}, fmt.Errorf("%w: public code %q", ErrUnsafePath, publicCode)
	}
	if versionNo < 1 {
		return PutResult{}, fmt.Errorf("storage: invalid version %d", versionNo)
	}
	dir := path.Join("docs", publicCode, strconv.Itoa(versionNo))
	return l.put(dir, body, contentType)
}

func (l *Local) put(dir string, body []byte, contentType string) (PutResult, error) {
	if int64(len(body)) > l.maxBytes {
		return PutResult{}, fmt.Errorf("%w: %d > %d", ErrTooLarge, len(body), l.maxBytes)
	}
	sum := sha256.Sum256(body)
	hashHex := hex.EncodeToString(sum[:])
	rel := path.Join(dir, hashHex+"."+extFor(contentType))
	abs, err := l.Abs(rel)
	if err != nil {
		return PutResult{}, err
	}

	res := PutResult{RelPath: rel, Absolute: abs, SHA256: hashHex, Size: int64(len(body))}

	if fi, statErr := os.Stat(abs); statErr == nil && fi.Size() == int64(len(body)) {
		res.Deduplicated = true
		return res, nil // content-addressed: same hash implies same bytes
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		return PutResult{}, fmt.Errorf("storage: mkdir: %w", err)
	}

	// Atomic write: temp file in tmp/, fsync, rename into place.
	tmp, err := os.CreateTemp(filepath.Join(l.root, "tmp"), "put-*")
	if err != nil {
		return PutResult{}, fmt.Errorf("storage: temp: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after successful rename

	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return PutResult{}, fmt.Errorf("storage: write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return PutResult{}, fmt.Errorf("storage: fsync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return PutResult{}, fmt.Errorf("storage: close: %w", err)
	}
	if err := os.Rename(tmpName, abs); err != nil {
		return PutResult{}, fmt.Errorf("storage: rename: %w", err)
	}
	// Durability of the directory entry itself.
	if d, err := os.Open(filepath.Dir(abs)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return res, nil
}

// Abs resolves a storage-relative path to an absolute one. Any path that
// could escape the root — absolute paths, "..", "." segments, NUL bytes — is
// rejected outright rather than silently normalised, so two different strings
// can never alias to the same object (which would make signatures reusable).
func (l *Local) Abs(rel string) (string, error) {
	if rel == "" || strings.ContainsRune(rel, 0) {
		return "", ErrUnsafePath
	}
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(rel, "/") {
		return "", ErrUnsafePath
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." || seg == "." {
			return "", ErrUnsafePath
		}
	}
	abs := filepath.Join(l.root, filepath.FromSlash(rel))
	// Belt and braces: the joined result must still be under the root.
	if abs == l.root || !strings.HasPrefix(abs, l.root+string(os.PathSeparator)) {
		return "", ErrUnsafePath
	}
	return abs, nil
}

// Open returns a reader for a stored object.
func (l *Local) Open(rel string) (ReadCloser, error) {
	return l.openFile(rel)
}

// openFile is the file-typed variant used where the caller needs metadata
// (Content-Length) rather than just bytes.
func (l *Local) openFile(rel string) (*os.File, error) {
	abs, err := l.Abs(rel)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

// Exists reports whether an object is present.
func (l *Local) Exists(rel string) bool {
	abs, err := l.Abs(rel)
	if err != nil {
		return false
	}
	_, statErr := os.Stat(abs)
	return statErr == nil
}

// Delete removes an object (used when a legal review rejects a document).
func (l *Local) Delete(rel string) error {
	abs, err := l.Abs(rel)
	if err != nil {
		return err
	}
	err = os.Remove(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	return err
}

// SweepTemp removes staging files left behind by crashed writes. A put writes to
// tmp/, fsyncs and renames, so anything still in tmp/ is either in flight (young)
// or was abandoned (old) — and nothing else ever cleans it up.
func (l *Local) SweepTemp(olderThan time.Duration) (removed int, freed int64, err error) {
	dir := filepath.Join(l.root, "tmp")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	cutoff := time.Now().Add(-olderThan)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil || info.ModTime().After(cutoff) {
			continue
		}
		if rmErr := os.Remove(filepath.Join(dir, e.Name())); rmErr != nil {
			return removed, freed, rmErr
		}
		removed++
		freed += info.Size()
	}
	return removed, freed, nil
}

// Usage walks the tree and reports file count and total bytes.
// Wire this to a Prometheus gauge; local disks fill up silently.
func (l *Local) Usage() (files int, bytes int64, err error) {
	err = filepath.WalkDir(l.root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "tmp" {
				return fs.SkipDir
			}
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		files++
		bytes += info.Size()
		return nil
	})
	return files, bytes, err
}

// ---------------------------------------------------------------------------
// Signed URLs — the local stand-in for S3 presigned GETs.
// ---------------------------------------------------------------------------

// SignPath returns "/files/{rel}?exp={unix}&sig={hmac}" valid for ttl.
func (l *Local) SignPath(rel string, ttl time.Duration, now time.Time) (string, error) {
	if _, err := l.Abs(rel); err != nil {
		return "", err
	}
	exp := now.Add(ttl).Unix()
	sig := l.sign(rel, exp)
	return fmt.Sprintf("/files/%s?exp=%d&sig=%s", strings.TrimPrefix(rel, "/"), exp, sig), nil
}

func (l *Local) sign(rel string, exp int64) string {
	mac := hmac.New(sha256.New, l.signKey)
	mac.Write([]byte(rel))
	mac.Write([]byte("|"))
	mac.Write([]byte(strconv.FormatInt(exp, 10)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifySignature validates a signed URL's exp/sig pair.
func (l *Local) VerifySignature(rel, expRaw, sig string, now time.Time) error {
	exp, err := strconv.ParseInt(expRaw, 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	if now.Unix() > exp {
		return ErrBadSignature
	}
	want := l.sign(rel, exp)
	// constant-time compare
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return ErrBadSignature
	}
	return nil
}

// ServeHTTP streams an object for a verified signed URL. It deliberately does
// not do content negotiation, ranges or caching headers beyond the basics:
// these are small PDFs and HTML snapshots, and every response is private.
func (l *Local) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/files/")
	if rel == "" || rel == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	if err := l.VerifySignature(rel, r.URL.Query().Get("exp"), r.URL.Query().Get("sig"), time.Now()); err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := l.openFile(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// The stored extension records what the *portal claimed*, and portals get it
	// wrong: a PDF download served from a .html endpoint is stored as .html. So
	// the first bytes decide, and the extension is only the fallback.
	ctype := sniffFile(f, filepath.Ext(rel))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, max-age=300")
	// Never render scraped content inline on our origin. Every one of these
	// files came from somebody else's server; PDFs can carry JavaScript and
	// HTML can carry anything, so all of it downloads as an attachment. A
	// sandbox CSP backs that up for the text types a browser might still open.
	if strings.HasPrefix(ctype, "text/html") || strings.HasPrefix(ctype, "image/svg") {
		h.Set("Content-Security-Policy", "sandbox")
	}
	h.Set("Content-Disposition", "attachment")
	_, _ = io.Copy(w, f)
}

// sniffFile returns the type the bytes actually are, falling back to the
// extension when the first bytes are inconclusive (an HTML page, which has no
// magic number, must not be relabelled "text/plain").
func sniffFile(f io.ReadSeeker, ext string) string {
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	_, _ = f.Seek(0, io.SeekStart)
	if n <= 0 {
		return mime.TypeByExtension(ext)
	}
	byExt := mime.TypeByExtension(ext)
	sniffed := strings.Split(http.DetectContentType(head[:n]), ";")[0]
	switch {
	case strings.HasPrefix(sniffed, "application/pdf"),
		strings.HasPrefix(sniffed, "image/"),
		sniffed == "application/zip":
		return sniffed
	case sniffed == "text/plain" && byExt != "":
		// DetectContentType reports text/plain for anything printable; the
		// extension is the better evidence for HTML, JSON and CSS.
		return byExt
	default:
		if byExt != "" {
			return byExt
		}
		return sniffed
	}
}

// extFor maps a content type to a file extension. Keeping the extension in the
// filename makes the tree browsable with `find`/`file` during incident response.
func extFor(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch ct {
	case "text/html", "application/xhtml+xml":
		return "html"
	case "application/json":
		return "json"
	case "application/pdf":
		return "pdf"
	case "text/plain":
		return "txt"
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "application/msword":
		return "doc"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	case "application/vnd.ms-excel":
		return "xls"
	case "application/zip":
		return "zip"
	default:
		return "bin"
	}
}
