package storage

import (
	"time"
)

// Store is the object-store seam required by ADR-0002 §6: the local driver is
// what we ship, but an S3 driver must be a drop-in replacement. Every method
// here is implemented by *Local and by nothing else today — the interface
// exists so callers (the document service, the download endpoint, the metrics
// collector) never reach for a filesystem path.
//
// Keys are storage-relative and opaque: "docs/TR-000142/1/<sha>.pdf". Callers
// may store the string in the database, but they must not parse it or join it
// onto a directory themselves.
type Store interface {
	// Put stores body under dir and returns its content-addressed key. Storing
	// identical bytes twice does no work twice.
	Put(dir string, body []byte, contentType string) (PutResult, error)
	// Open returns a reader for a stored key.
	Open(key string) (ReadCloser, error)
	// Exists reports whether the key is present.
	Exists(key string) bool
	// Delete removes the key (legal rejection, infected file, retention sweep).
	Delete(key string) error
	// SignPath mints a time-limited read URL for the key.
	SignPath(key string, ttl time.Duration, now time.Time) (string, error)
	// Usage reports how much the store holds: the input to the capacity alert.
	Usage() (files int, bytes int64, err error)
}

// ReadCloser is io.ReadCloser, named so the interface documents what it hands
// back without forcing callers to import io for the type alone.
type ReadCloser interface {
	Read(p []byte) (int, error)
	Close() error
}

// Put stores body under dir. It is the generic entry point of Store; PutRaw and
// PutDocument are the two policies built on top of it.
func (l *Local) Put(dir string, body []byte, contentType string) (PutResult, error) {
	return l.put(dir, body, contentType)
}

// var _ makes the compiler enforce the ADR's promise instead of a code review.
var _ Store = (*Local)(nil)
