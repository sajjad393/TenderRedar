package extract_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	. "github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/pipeline"
	"github.com/tenderradar/backend/internal/storage"
)

// TestExportRefusesOverCapWithoutAFile is the row cap from report §7.5. The
// important half is the refusal: an export that silently stops at 20 000 rows
// looks complete, and somebody bids on a tender list that is missing entries.
// The test uses a small Limit so the same code path runs in milliseconds.
func TestExportRefusesOverCapWithoutAFile(t *testing.T) {
	ctx := context.Background()
	pool := newTestPool(t)
	suffix := time.Now().UnixNano()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var ownerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name, role, email_verified_at)
		VALUES ($1, 'x', 'Export Cap Owner', 'user', now()) RETURNING id::text`,
		fmt.Sprintf("export-cap-%d@example.test", suffix)).Scan(&ownerID); err != nil {
		t.Fatalf("insert owner: %v", err)
	}

	const domain = "export-cap.example"
	var siteID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO web_sites (owner_id, name, base_url, domain, category_hint, status)
		VALUES ($1, $2, $3, $4, 'tender', 'active') RETURNING id::text`,
		ownerID, fmt.Sprint("export-cap-", suffix), "https://"+domain+"/", domain).Scan(&siteID); err != nil {
		t.Fatalf("insert site: %v", err)
	}

	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `DELETE FROM web_exports WHERE owner_id = $1`, ownerID)
		_, _ = pool.Exec(c, `DELETE FROM web_record_changes WHERE record_id IN (SELECT id FROM web_records WHERE site_id = $1)`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM web_records WHERE site_id = $1`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM web_sites WHERE id = $1`, siteID)
		_, _ = pool.Exec(c, `DELETE FROM users WHERE id = $1`, ownerID)
	})

	for i := 0; i < 3; i++ {
		if _, err := pool.Exec(ctx, `
			INSERT INTO web_records (site_id, canonical_url, source_url, title, category, fields, content_hash)
			VALUES ($1, $2, $2, $3, 'tender', $4::jsonb, $5)`,
			siteID, fmt.Sprintf("https://%s/tenders/%d", domain, i+1),
			fmt.Sprintf("Tender %d", i+1),
			fmt.Sprintf(`{"closing_date":"2027-0%d-15","organization":"CDA"}`, i+1),
			fmt.Sprint("hash-", suffix, "-", i)); err != nil {
			t.Fatalf("insert record %d: %v", i, err)
		}
	}

	files, err := storage.NewLocal(t.TempDir(), []byte("0123456789abcdef0123456789abcdef"), 1<<20)
	if err != nil {
		t.Fatalf("storage: %v", err)
	}
	store := NewStore(pool)
	router := pipeline.NewExtractTenderRouter(ingestion.NewStore(pool), pool, logger)
	svc := NewService(store, NewEngine(store, &flakyFetcher{}, router, logger), &flakyFetcher{}, files, logger)

	// Over the cap: refused, with the numbers the UI needs.
	_, err = svc.Export(ctx, ownerID, ExportRequest{SiteID: siteID, Format: "csv", Limit: 2})
	var tooLarge *ExportTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("export of 3 records with a cap of 2 returned %v, want ExportTooLargeError", err)
	}
	if tooLarge.Matched != 3 || tooLarge.MaxRows != 2 {
		t.Fatalf("matched=%d max=%d, want 3/2", tooLarge.Matched, tooLarge.MaxRows)
	}
	if !errors.Is(err, ErrExportTooLarge) {
		t.Fatal("the API maps ErrExportTooLarge; the error must unwrap to it")
	}

	var exports int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM web_exports WHERE owner_id = $1`, ownerID).Scan(&exports); err != nil {
		t.Fatalf("count exports: %v", err)
	}
	if exports != 0 {
		t.Fatalf("%d export row(s) were recorded for a refused export, want 0", exports)
	}

	// Under the cap: a real file, so the guard is not blocking ordinary use.
	ok, err := svc.Export(ctx, ownerID, ExportRequest{SiteID: siteID, Format: "csv", Limit: 3})
	if err != nil {
		t.Fatalf("export at the cap: %v", err)
	}
	if ok.RecordCount != 3 {
		t.Fatalf("record count = %d, want 3", ok.RecordCount)
	}
	if ok.StorageKey == "" {
		t.Fatal("a generated export must be stored")
	}
}
