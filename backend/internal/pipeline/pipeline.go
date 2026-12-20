// Package pipeline is the ingestion loop: fetch one source, normalise every
// record, resolve its issuer, deduplicate, persist, and log the outcome. It is
// the only place where the layers are wired together, which keeps connectors,
// parsers and repositories individually testable.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/sources"
)

// SyncStats mirrors the columns of source_sync_logs.
type SyncStats struct {
	Source      string
	Fetched     int
	Created     int
	Updated     int
	Unchanged   int
	Versioned   int
	Excluded    int
	OutOfScope  int
	Quarantined int
	Failed      int
	Warnings    int
	Documents   int // document links queued for the document pass
	Duration    time.Duration
	Err         error
}

// Runner executes one source sync.
type Runner struct {
	Store *ingestion.Store
	Log   *slog.Logger
	Now   func() time.Time
	// Snapshots, when set, stores the raw bytes of every page we parse so a
	// parser fix can be replayed without re-crawling (spec §2.1 step 3).
	Snapshots *sources.Snapshotter
	// QueueDocuments, when set, records document links for the document pass.
	// It is a function rather than a package import so the pipeline keeps no
	// dependency on the fetcher/OCR stack and stays testable without either.
	QueueDocuments func(ctx context.Context, tenderID, sourceID string, docs []sources.RawDocument) (int, error)
}

func New(store *ingestion.Store, log *slog.Logger) *Runner {
	return &Runner{Store: store, Log: log, Now: time.Now}
}

// Sync fetches and persists one source. A failing record never aborts the
// batch: the rest of the page is still worth having, and the failure count is
// what the source health dashboard needs.
func (r *Runner) Sync(ctx context.Context, src sources.TenderSource, sourceID string, since time.Time) (SyncStats, error) {
	start := r.Now()
	stats := SyncStats{Source: src.Code()}

	raws, err := src.Fetch(ctx, since)
	if err != nil {
		stats.Err = err
		stats.Duration = r.Now().Sub(start)
		return stats, fmt.Errorf("%s: fetch: %w", src.Code(), err)
	}
	stats.Fetched = len(raws)

	for i := range raws {
		raw := &raws[i]
		if raw.OrganizationRaw == "" {
			stats.Failed++
			r.Log.Warn("record without an issuing organisation", "source", src.Code(), "external_id", raw.ExternalID)
			continue
		}

		org, err := r.Store.ResolveOrganization(ctx, raw.OrganizationRaw)
		if err != nil {
			if errors.Is(err, ingestion.ErrNoOrganization) {
				// Onboard the org, keep the record out of the directory.
				stats.Quarantined++
				r.Log.Warn("unknown organisation, record quarantined",
					"source", src.Code(), "external_id", raw.ExternalID, "org", raw.OrganizationRaw)
				continue
			}
			stats.Failed++
			r.Log.Error("organisation lookup failed", "source", src.Code(), "err", err)
			continue
		}

		tender, warns := ingestion.Normalize(*raw, org, r.Now())
		stats.Warnings += len(warns)
		for _, w := range warns {
			r.Log.Warn("data warning", "source", src.Code(), "external_id", raw.ExternalID, "warning", w)
		}

		// Auctions, jobs and unclassified notices never reach the directory.
		if ingestion.IsExcluded(tender.NoticeType) {
			stats.Excluded++
			continue
		}
		if !tender.InScope {
			stats.OutOfScope++
		}

		res, err := r.Store.UpsertTender(ctx, tender, sourceID)
		if err != nil {
			stats.Failed++
			r.Log.Error("upsert failed", "source", src.Code(), "external_id", raw.ExternalID, "err", err)
			continue
		}
		switch {
		case res.Created:
			stats.Created++
		case res.NewVersion:
			stats.Updated++
			stats.Versioned++
		default:
			// Re-fetch with an identical content hash: proof of life, not a change.
			stats.Unchanged++
		}

		// Document links are queued, not fetched: downloading and OCRing a
		// notice is orders of magnitude slower than parsing the listing, and a
		// slow PDF must never delay the next source's sync.
		if len(raw.Documents) > 0 && r.QueueDocuments != nil {
			n, err := r.QueueDocuments(ctx, res.TenderID, sourceID, raw.Documents)
			if err != nil {
				// A document problem must not lose a correctly stored tender.
				r.Log.Warn("could not queue documents", "source", src.Code(),
					"tender", res.PublicCode, "err", err)
			}
			stats.Documents += n
		}
	}

	stats.Duration = r.Now().Sub(start)
	r.Log.Info("source synced",
		"source", stats.Source, "fetched", stats.Fetched, "created", stats.Created,
		"updated", stats.Updated, "unchanged", stats.Unchanged, "excluded", stats.Excluded,
		"quarantined", stats.Quarantined, "failed", stats.Failed,
		"warnings", stats.Warnings, "duration_ms", stats.Duration.Milliseconds())
	return stats, nil
}

// RecordSyncLog writes the audit row for one pass and updates the source's
// health counters. It is deliberately separate from Sync so a logging failure
// can never lose fetched data.
func RecordSyncLog(ctx context.Context, store *ingestion.Store, sourceID string, stats SyncStats) error {
	return store.RecordSync(ctx, sourceID, SyncLogRow(sourceID, stats))
}

// SyncLogRow is the sync_logs row for a finished crawl, so a run that opened a
// 'running' row at the start can close exactly the same shape of record.
func SyncLogRow(sourceID string, stats SyncStats) ingestion.SyncLog {
	return ingestion.SyncLog{
		JobType: "sync",
		Status:  syncStatus(stats),
		Fetched: stats.Fetched,
		Created: stats.Created,
		Updated: stats.Updated,
		Skipped: stats.Excluded + stats.Quarantined,
		Failed:  stats.Failed,
		Error:   errorText(stats.Err),
		Metadata: map[string]any{
			"versioned":    stats.Versioned,
			"out_of_scope": stats.OutOfScope,
			"warnings":     stats.Warnings,
			"documents":    stats.Documents,
			"duration_ms":  stats.Duration.Milliseconds(),
		},
	}
}

func syncStatus(s SyncStats) string {
	switch {
	case s.Err != nil:
		return "failed"
	case s.Failed > 0:
		return "partial"
	default:
		return "success"
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
