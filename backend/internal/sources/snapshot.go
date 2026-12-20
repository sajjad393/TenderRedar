package sources

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/storage"
)

// Snapshotter persists raw bytes *before* parsing (spec §2.1 step 3) and
// indexes them in source_documents. Re-running a parser replays these bytes
// instead of re-hitting a government server.
type Snapshotter struct {
	Store *storage.Local
	Pool  *pgxpool.Pool
	// DefaultRetention is how long raw HTML is kept (spec: 90 days).
	DefaultRetention time.Duration
}

// NewSnapshotter wires the store and pool.
func NewSnapshotter(store *storage.Local, pool *pgxpool.Pool) *Snapshotter {
	return &Snapshotter{Store: store, Pool: pool, DefaultRetention: 90 * 24 * time.Hour}
}

// Save stores the raw bytes and indexes them in source_documents.
// It is idempotent: identical bytes dedupe in the store, and the unique
// (source_id, external_id, sha256_hash) constraint makes the row insert a no-op.
func (s *Snapshotter) Save(ctx context.Context, sourceID, sourceCode, externalID, sourceURL, contentType string, body []byte, fetchedAt time.Time) (storage.PutResult, error) {
	res, err := s.Store.PutRaw(sourceCode, externalID, fetchedAt, body, contentType)
	if err != nil {
		return storage.PutResult{}, fmt.Errorf("snapshot: store: %w", err)
	}

	retention := fetchedAt.Add(s.DefaultRetention)
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO source_documents
			(source_id, external_id, source_url, content_type, sha256_hash, storage_key,
			 byte_size, http_status, fetched_at, retention_until)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (source_id, external_id, sha256_hash) DO NOTHING`,
		sourceID, externalID, sourceURL, contentType, res.SHA256, res.RelPath,
		res.Size, 200, fetchedAt, retention)
	if err != nil {
		return res, fmt.Errorf("snapshot: index row: %w", err)
	}
	return res, nil
}
