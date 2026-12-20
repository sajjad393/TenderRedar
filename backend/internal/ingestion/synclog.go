package ingestion

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// SyncLog is the audit record for one source pass.
type SyncLog struct {
	JobType  string
	Status   string
	Fetched  int
	Created  int
	Updated  int
	Skipped  int
	Failed   int
	Error    string
	Metadata map[string]any
}

// RecordSync writes a source_sync_logs row and updates the source health
// counters in one transaction, so "last_sync_at moved" and "there is a log
// explaining it" can never disagree.
func (s *Store) RecordSync(ctx context.Context, sourceID string, log SyncLog) error {
	meta, err := json.Marshal(log.Metadata)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO source_sync_logs
			(source_id, job_type, status, finished_at, items_fetched, items_created,
			 items_updated, items_skipped, items_failed, error_message, metadata)
		VALUES ($1, $2, $3, now(), $4, $5, $6, $7, $8, NULLIF($9, ''), $10)`,
		sourceID, log.JobType, log.Status, log.Fetched, log.Created,
		log.Updated, log.Skipped, log.Failed, log.Error, meta); err != nil {
		return fmt.Errorf("insert sync log: %w", err)
	}

	if err := updateSourceHealth(ctx, tx, sourceID, log.Status, log.Error); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// StartSyncLog writes the 'running' row before the crawl begins. Without it a
// worker that dies mid-sync leaves no trace at all: the log looks like the run
// never happened, and "is something running?" has no answer.
func (s *Store) StartSyncLog(ctx context.Context, sourceID, jobType, workerID string) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO source_sync_logs (source_id, job_type, status, worker_id)
		VALUES ($1, $2, 'running', NULLIF($3, ''))
		RETURNING id::text`, sourceID, jobType, workerID).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("start sync log: %w", err)
	}
	return id, nil
}

// FinishSyncLog closes a running row with the outcome of the crawl, and updates
// the source's health counters in the same transaction. Both halves matter: a
// probe that succeeds must reset the circuit breaker, or the source stays
// tripped forever after one bad afternoon.
func (s *Store) FinishSyncLog(ctx context.Context, logID string, log SyncLog) error {
	meta, err := json.Marshal(log.Metadata)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var sourceID string
	if err := tx.QueryRow(ctx, `
		UPDATE source_sync_logs SET
			status = $2,
			finished_at = now(),
			items_fetched = $3,
			items_created = $4,
			items_updated = $5,
			items_skipped = $6,
			items_failed = $7,
			error_message = NULLIF($8, ''),
			metadata = $9
		WHERE id = $1
		RETURNING source_id::text`,
		logID, log.Status, log.Fetched, log.Created, log.Updated, log.Skipped,
		log.Failed, log.Error, meta).Scan(&sourceID); err != nil {
		return fmt.Errorf("finish sync log: %w", err)
	}
	if err := updateSourceHealth(ctx, tx, sourceID, log.Status, log.Error); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// updateSourceHealth moves the breaker: a failure counts against the source and
// records when it happened; anything else clears the slate.
func updateSourceHealth(ctx context.Context, tx pgx.Tx, sourceID, status, errText string) error {
	var err error
	if status == "failed" {
		_, err = tx.Exec(ctx, `
			UPDATE tender_sources SET
				last_sync_at = now(),
				last_error = NULLIF($2, ''),
				last_failure_at = now(),
				consecutive_failures = consecutive_failures + 1,
				updated_at = now()
			WHERE id = $1`, sourceID, errText)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE tender_sources SET
				last_sync_at = now(),
				last_success_at = now(),
				last_error = NULL,
				last_failure_at = NULL,
				consecutive_failures = 0,
				updated_at = now()
			WHERE id = $1`, sourceID)
	}
	if err != nil {
		return fmt.Errorf("update source health: %w", err)
	}
	return nil
}

// MarkSourceFailing is used when the failure happens before any records exist
// (DNS failure, robots disallow, circuit open) so the dashboard still sees it.
func (s *Store) MarkSourceFailing(ctx context.Context, sourceID string, err error) error {
	_, execErr := s.pool.Exec(ctx, `
		UPDATE tender_sources SET
			last_sync_at = now(),
			last_error = $2,
			last_failure_at = now(),
			consecutive_failures = consecutive_failures + 1,
			updated_at = now()
		WHERE id = $1`, sourceID, err.Error())
	return execErr
}

// SourceHealth is what the admin dashboard shows per source.
type SourceHealth struct {
	Code                string
	Name                string
	LastSyncAt          *time.Time
	LastSuccessAt       *time.Time
	LastError           *string
	ConsecutiveFailures int
	LegalReviewStatus   string
}

func (s *Store) ListSourceHealth(ctx context.Context) ([]SourceHealth, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT code, name, last_sync_at, last_success_at, last_error,
		       consecutive_failures, legal_review_status
		FROM tender_sources
		ORDER BY code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SourceHealth
	for rows.Next() {
		var h SourceHealth
		if err := rows.Scan(&h.Code, &h.Name, &h.LastSyncAt, &h.LastSuccessAt,
			&h.LastError, &h.ConsecutiveFailures, &h.LegalReviewStatus); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
