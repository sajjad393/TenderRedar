package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AbandonedAfter is how old a 'running' sync log must be before we assume its
// worker is gone rather than busy. A sync that legitimately takes longer than
// this would be recorded twice; that is the lesser evil compared with a source
// that looks forever in-progress and can never be trusted again.
const AbandonedAfter = 45 * time.Minute

// ReclaimAbandonedSyncLogs closes sync logs left behind by a worker that was
// killed mid-run (crash, OOM, `docker compose down` without grace). Without
// this, "is a sync running?" is unanswerable and the log table grows rows that
// will never finish.
func ReclaimAbandonedSyncLogs(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) (int64, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE source_sync_logs
		SET status = 'abandoned',
		    finished_at = now(),
		    error_message = COALESCE(error_message, 'worker stopped before finishing this run')
		WHERE status = 'running' AND started_at < now() - $1::interval`,
		AbandonedAfter.String())
	if err != nil {
		return 0, fmt.Errorf("reclaim abandoned sync logs: %w", err)
	}
	if n := tag.RowsAffected(); n > 0 && logger != nil {
		logger.Warn("closed sync logs left behind by a dead worker",
			"count", n, "older_than", AbandonedAfter.String())
	}
	return tag.RowsAffected(), nil
}

// SweepDeadlines closes tenders whose deadline has passed but whose status
// still says otherwise. It is the one piece of the catalogue we can keep true
// without visiting a single portal: time is the source of truth.
//
// A one-hour grace period protects a notice whose deadline was recorded as a
// date-only value — "closing on 20 Jan" must not flip to closed at 00:00:01
// when the office is still accepting submissions that morning.
func SweepDeadlines(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) (int64, error) {
	rows, err := pool.Query(ctx, `
		UPDATE tenders t
		SET status = 'closed',
		    -- status_evidence has no 'deadline_passed': closing because the
		    -- deadline went by is exactly what inferred_from_deadline means.
		    status_source = 'inferred_from_deadline',
		    updated_at = now()
		WHERE t.status IN ('open', 'closing_soon', 'upcoming')
		  AND t.closing_date IS NOT NULL
		  AND t.closing_date < now() - interval '1 hour'
		  AND t.is_published = TRUE
		RETURNING t.id::text, t.current_version`)
	if err != nil {
		return 0, fmt.Errorf("sweep deadlines: %w", err)
	}
	type changed struct {
		id      string
		version int
	}
	var list []changed
	for rows.Next() {
		var c changed
		if err := rows.Scan(&c.id, &c.version); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// Record why it changed: a status that flips with no history is
	// indistinguishable from a bug when someone asks about it later.
	for _, c := range list {
		if _, err := pool.Exec(ctx, `
			INSERT INTO tender_changes (tender_id, version_no, field_name, old_value, new_value)
			VALUES ($1, $2, 'status', 'open', 'closed')`, c.id, c.version); err != nil {
			return int64(len(list)), fmt.Errorf("record deadline change for %s: %w", c.id, err)
		}
	}
	if len(list) > 0 && logger != nil {
		logger.Info("closed tenders whose deadline passed", "count", len(list))
	}
	return int64(len(list)), nil
}

// RecheckStale asks for a re-crawl of sources that own notices older than
// maxAge, by queueing sync requests rather than fetching anything here.
//
// Going through the queue matters: it is the same path an operator's "sync now"
// takes, it deduplicates against a request already pending (partial unique index
// in 0006), and the connector only ever runs inside a locked scheduling pass.
func RecheckStale(ctx context.Context, pool *pgxpool.Pool, maxAge time.Duration, limit int, logger *slog.Logger) (int64, error) {
	rows, err := pool.Query(ctx, `
		WITH stale AS (
			SELECT DISTINCT t.primary_source_id AS source_id
			FROM tenders t
			WHERE t.is_published = TRUE
			  AND t.status IN ('open', 'closing_soon', 'upcoming')
			  AND t.last_verified_at < now() - $1::interval
			LIMIT $2
		)
		INSERT INTO sync_requests (source_id, requested_by, status, reason)
		SELECT s.source_id, NULL, 'queued', 'recheck: notice not verified recently'
		FROM stale s
		JOIN tender_sources ts ON ts.id = s.source_id
		 AND ts.is_enabled = TRUE
		 -- A "manual" source has no connector to run: queueing it would only
		 -- produce a pass that logs "no connector" forever.
		 AND ts.collection_method <> 'manual_import' 
		ON CONFLICT DO NOTHING
		RETURNING source_id::text`,
		maxAge.String(), limit)
	if err != nil {
		return 0, fmt.Errorf("queue rechecks: %w", err)
	}
	var n int64
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return n, err
		}
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return n, err
	}
	if n > 0 && logger != nil {
		logger.Info("queued re-check syncs for stale notices", "sources", n, "older_than", maxAge.String())
	}
	return n, nil
}

// PrunedDocument is one expired document, already removed from the database.
type PrunedDocument struct {
	StorageKey string
}

// PruneExpiredDocuments deletes document rows whose retention window has
// passed and returns the storage keys so the caller can remove the files. The
// rows go first: a file we failed to delete is wasted bytes, but a row we
// failed to delete is a promise we broke (spec §9.5 / source licence terms).
func PruneExpiredDocuments(ctx context.Context, pool *pgxpool.Pool, limit int, logger *slog.Logger) ([]PrunedDocument, error) {
	// Both tables can carry a retention window: source_documents holds what came
	// off a portal, tender_documents holds the copies we actually serve. A row
	// whose window has passed is deleted either way, and its file is handed back
	// to the caller to remove from disk.
	rows, err := pool.Query(ctx, `
		WITH expired_td AS (
			SELECT id, storage_key, 'tender' AS kind FROM tender_documents
			WHERE retention_until IS NOT NULL AND retention_until < now()
			LIMIT $1
		), gone_td AS (
			DELETE FROM tender_documents d USING expired_td e WHERE d.id = e.id
			RETURNING d.storage_key, e.kind
		), expired_sd AS (
			SELECT id, storage_key, 'source' AS kind FROM source_documents
			WHERE retention_until IS NOT NULL AND retention_until < now()
			LIMIT $1
		), gone_sd AS (
			DELETE FROM source_documents d USING expired_sd e WHERE d.id = e.id
			RETURNING d.storage_key, e.kind
		)
		SELECT storage_key, kind FROM gone_td
		UNION ALL
		SELECT storage_key, kind FROM gone_sd`, limit)
	if err != nil {
		return nil, fmt.Errorf("prune expired documents: %w", err)
	}
	defer rows.Close()

	var out []PrunedDocument
	for rows.Next() {
		var key *string
		var kind string
		if err := rows.Scan(&key, &kind); err != nil {
			return nil, err
		}
		if key != nil && *key != "" {
			out = append(out, PrunedDocument{StorageKey: *key})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 && logger != nil {
		logger.Info("pruned documents past their retention window", "count", len(out))
	}
	return out, nil
}
