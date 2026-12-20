// Package admin implements the operator-facing write surface (spec §6.3).
//
// Two rules shape everything here:
//
//  1. Every mutation is audited. audit_logs rows are written in the same
//     transaction as the change, so "who turned CDA off?" has an answer that
//     cannot drift from reality.
//  2. A review is resolved, not deleted. The record keeps its history; the
//     operator adds a note and, where the review type demands it, an outcome
//     (a closing date, an organisation link, a merge target).
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when the entity named by the caller does not exist.
var ErrNotFound = errors.New("admin: not found")

// ErrConflict is returned when a request is valid but the current state makes
// it impossible (merging a tender into itself, resolving a review twice).
var ErrConflict = errors.New("admin: conflict")

// Repo is the admin data layer. It is deliberately the only place that knows
// which columns an operator may change.
type Repo struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool, now: time.Now} }

// ---------------------------------------------------------------------------
// Dashboard
// ---------------------------------------------------------------------------

// Dashboard is the operator's landing page: is anything broken, and is anyone
// waiting on us?
type Dashboard struct {
	Tenders   TenderCounts   `json:"tenders"`
	Reviews   ReviewCounts   `json:"reviews"`
	Documents DocumentCounts `json:"documents"`
	Sources   SourceHealth   `json:"sources"`
	Sync      SyncRecency    `json:"sync"`
	Imports   int            `json:"imports_last_7d"`
}

type TenderCounts struct {
	Total       int            `json:"total"`
	Published   int            `json:"published"`
	ByStatus    map[string]int `json:"by_status"`
	NewLast24h  int            `json:"new_last_24h"`
	NoDeadline  int            `json:"without_closing_date"`
	Merged      int            `json:"merged"`
	Unpublished int            `json:"unpublished"`
}

type ReviewCounts struct {
	Open     int            `json:"open"`
	ByType   map[string]int `json:"by_type"`
	OldestAt *time.Time     `json:"oldest_open_at,omitempty"`
}

type DocumentCounts struct {
	Total        int `json:"total"`
	PendingScan  int `json:"pending_scan"`
	Infected     int `json:"infected"`
	OCRUnavail   int `json:"ocr_unavailable"`
	TextOK       int `json:"text_extracted"`
	StoredCopies int `json:"stored_copies"`
}

type SourceHealth struct {
	Total     int `json:"total"`
	Enabled   int `json:"enabled"`
	Failing   int `json:"failing"` // consecutive_failures > 0
	PendingLe int `json:"pending_legal_review"`
}

type SyncRecency struct {
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastSyncAt    *time.Time `json:"last_sync_at,omitempty"`
	LastFailureAt *time.Time `json:"last_failure_at,omitempty"`
	StaleSources  int        `json:"sources_not_synced_24h"`
	QueuedSyncs   int        `json:"queued_sync_requests"`
}

func (r *Repo) Dashboard(ctx context.Context) (Dashboard, error) {
	var d Dashboard

	if err := r.pool.QueryRow(ctx, `
		SELECT count(*)::int,
		       count(*) FILTER (WHERE is_published AND merged_into_id IS NULL)::int,
		       count(*) FILTER (WHERE NOT is_published AND merged_into_id IS NULL)::int,
		       count(*) FILTER (WHERE closing_date IS NULL AND merged_into_id IS NULL)::int,
		       count(*) FILTER (WHERE merged_into_id IS NOT NULL)::int,
		       count(*) FILTER (WHERE created_at > now() - interval '24 hours')::int
		FROM tenders`).Scan(&d.Tenders.Total, &d.Tenders.Published, &d.Tenders.Unpublished,
		&d.Tenders.NoDeadline, &d.Tenders.Merged, &d.Tenders.NewLast24h); err != nil {
		return d, fmt.Errorf("dashboard tenders: %w", err)
	}
	d.Tenders.ByStatus = map[string]int{}
	rows, err := r.pool.Query(ctx,
		`SELECT status::text, count(*)::int FROM tenders
		 WHERE merged_into_id IS NULL GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return d, fmt.Errorf("dashboard status: %w", err)
	}
	if err := collectMap(rows, d.Tenders.ByStatus); err != nil {
		return d, err
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT count(*)::int, min(created_at)
		FROM admin_reviews WHERE status = 'open'`).Scan(&d.Reviews.Open, &d.Reviews.OldestAt); err != nil {
		return d, fmt.Errorf("dashboard reviews: %w", err)
	}
	d.Reviews.ByType = map[string]int{}
	rows, err = r.pool.Query(ctx,
		`SELECT review_type::text, count(*)::int FROM admin_reviews
		 WHERE status = 'open' GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return d, fmt.Errorf("dashboard review types: %w", err)
	}
	if err := collectMap(rows, d.Reviews.ByType); err != nil {
		return d, err
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT count(*)::int,
		       count(*) FILTER (WHERE scan_status = 'pending')::int,
		       count(*) FILTER (WHERE scan_status = 'infected')::int,
		       count(*) FILTER (WHERE ocr_status = 'unavailable')::int,
		       count(*) FILTER (WHERE ocr_status = 'done')::int,
		       count(*) FILTER (WHERE storage_key IS NOT NULL)::int
		FROM tender_documents`).Scan(&d.Documents.Total, &d.Documents.PendingScan,
		&d.Documents.Infected, &d.Documents.OCRUnavail, &d.Documents.TextOK,
		&d.Documents.StoredCopies); err != nil {
		return d, fmt.Errorf("dashboard documents: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT count(*)::int,
		       count(*) FILTER (WHERE is_enabled)::int,
		       count(*) FILTER (WHERE consecutive_failures > 0)::int,
		       count(*) FILTER (WHERE legal_review_status = 'pending')::int
		FROM tender_sources`).Scan(&d.Sources.Total, &d.Sources.Enabled,
		&d.Sources.Failing, &d.Sources.PendingLe); err != nil {
		return d, fmt.Errorf("dashboard sources: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
		SELECT max(last_success_at), max(last_sync_at),
		       count(*) FILTER (WHERE is_enabled AND (last_sync_at IS NULL
		              OR last_sync_at < now() - interval '24 hours'))::int
		FROM tender_sources`).Scan(&d.Sync.LastSuccessAt, &d.Sync.LastSyncAt,
		&d.Sync.StaleSources); err != nil {
		return d, fmt.Errorf("dashboard sync: %w", err)
	}
	// The most recent *unsuccessful* run comes from the log, not from a column:
	// a source can fail a pass and still have an older last_sync_at.
	if err := r.pool.QueryRow(ctx, `
		SELECT max(started_at) FROM source_sync_logs
		WHERE status IN ('failed', 'partial')`).Scan(&d.Sync.LastFailureAt); err != nil {
		return d, fmt.Errorf("dashboard sync failures: %w", err)
	}
	if err := r.pool.QueryRow(ctx,
		`SELECT count(*)::int FROM sync_requests WHERE status = 'queued'`).Scan(&d.Sync.QueuedSyncs); err != nil {
		return d, fmt.Errorf("dashboard queued syncs: %w", err)
	}
	if err := r.pool.QueryRow(ctx,
		`SELECT count(*)::int FROM import_runs WHERE created_at > now() - interval '7 days'`).Scan(&d.Imports); err != nil {
		return d, fmt.Errorf("dashboard imports: %w", err)
	}
	return d, nil
}

func collectMap(rows pgx.Rows, into map[string]int) error {
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return err
		}
		into[k] = n
	}
	return rows.Err()
}

// ---------------------------------------------------------------------------
// Audit
// ---------------------------------------------------------------------------

// AuditEntry is one operator action.
type AuditEntry struct {
	ActorID    string         `json:"actor_id,omitempty"`
	Action     string         `json:"action"`
	EntityType string         `json:"entity_type"`
	EntityID   string         `json:"entity_id"`
	Changes    map[string]any `json:"changes"`
	IPAddress  string         `json:"ip_address,omitempty"`
}

// audit writes one row inside the caller's transaction.
func audit(ctx context.Context, tx pgx.Tx, e AuditEntry) error {
	changes, err := json.Marshal(e.Changes)
	if err != nil {
		return fmt.Errorf("audit: marshal changes: %w", err)
	}
	var actor any
	if e.ActorID != "" {
		actor = e.ActorID
	}
	var ip any
	if e.IPAddress != "" {
		ip = e.IPAddress
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO audit_logs (actor_id, action, entity_type, entity_id, changes, ip_address)
		VALUES ($1, $2, $3, $4, $5, $6)`, actor, e.Action, e.EntityType, e.EntityID, changes, ip)
	if err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}

// AuditTrail returns the most recent actions, newest first.
func (r *Repo) AuditTrail(ctx context.Context, limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.pool.Query(ctx, `
		SELECT a.created_at, a.action, a.entity_type, a.entity_id, a.changes,
		       COALESCE(u.email, ''), COALESCE(host(a.ip_address), '')
		FROM audit_logs a
		LEFT JOIN users u ON u.id = a.actor_id
		ORDER BY a.created_at DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var (
			at                            time.Time
			action, etype, eid, email, ip string
			changes                       []byte
		)
		if err := rows.Scan(&at, &action, &etype, &eid, &changes, &email, &ip); err != nil {
			return nil, err
		}
		var decoded any
		_ = json.Unmarshal(changes, &decoded)
		out = append(out, map[string]any{
			"at": at, "action": action, "entity_type": etype, "entity_id": eid,
			"changes": decoded, "actor": email, "ip": ip,
		})
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Sources
// ---------------------------------------------------------------------------

// SourceAdmin is a source row as an operator sees it: legal state, health and
// volume, in one place.
type SourceAdmin struct {
	ID                 string     `json:"id"`
	Code               string     `json:"code"`
	Name               string     `json:"name"`
	ListingURL         string     `json:"listing_url"`
	CollectionMethod   string     `json:"collection_method"`
	LegalReviewStatus  string     `json:"legal_review_status"`
	AllowDocumentCopy  bool       `json:"allow_document_copy"`
	IsEnabled          bool       `json:"is_enabled"`
	PollIntervalMin    int        `json:"poll_interval_minutes"`
	LastSyncAt         *time.Time `json:"last_sync_at,omitempty"`
	LastSuccessAt      *time.Time `json:"last_success_at,omitempty"`
	LastError          *string    `json:"last_error,omitempty"`
	ConsecutiveFailure int        `json:"consecutive_failures"`
	TenderCount        int        `json:"tender_count"`
	DocumentCount      int        `json:"document_count"`
	QueuedSyncs        int        `json:"queued_sync_requests"`
}

func (r *Repo) ListSources(ctx context.Context) ([]SourceAdmin, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT s.id::text, s.code, s.name, s.listing_url, s.collection_method::text,
		       s.legal_review_status::text, s.allow_document_copy, s.is_enabled,
		       s.poll_interval_minutes, s.last_sync_at, s.last_success_at, s.last_error,
		       s.consecutive_failures,
		       (SELECT count(*)::int FROM tenders t
		         WHERE t.primary_source_id = s.id AND t.merged_into_id IS NULL),
		       (SELECT count(*)::int FROM tender_documents d WHERE d.source_id = s.id),
		       (SELECT count(*)::int FROM sync_requests q
		         WHERE q.source_id = s.id AND q.status = 'queued')
		FROM tender_sources s
		ORDER BY s.code`)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	defer rows.Close()
	out := []SourceAdmin{}
	for rows.Next() {
		var s SourceAdmin
		if err := rows.Scan(&s.ID, &s.Code, &s.Name, &s.ListingURL, &s.CollectionMethod,
			&s.LegalReviewStatus, &s.AllowDocumentCopy, &s.IsEnabled, &s.PollIntervalMin,
			&s.LastSyncAt, &s.LastSuccessAt, &s.LastError, &s.ConsecutiveFailure,
			&s.TenderCount, &s.DocumentCount, &s.QueuedSyncs); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SourcePatch carries the fields an operator may change. Pointers distinguish
// "leave alone" from "set to false".
type SourcePatch struct {
	IsEnabled         *bool   `json:"is_enabled"`
	LegalReviewStatus *string `json:"legal_review_status"`
	AllowDocumentCopy *bool   `json:"allow_document_copy"`
	PollIntervalMin   *int    `json:"poll_interval_minutes"`
	Note              string  `json:"note"`
}

var validLegal = map[string]bool{
	"pending": true, "approved": true, "restricted_links_only": true, "rejected": true,
}

// PatchSource applies a change and writes the audit row. Approving a source
// requires a recorded reviewer: the schema has enforced that since 0003, and
// this method supplies it from the authenticated operator.
func (r *Repo) PatchSource(ctx context.Context, code string, p SourcePatch, actor AuditEntry) (SourceAdmin, error) {
	if p.LegalReviewStatus != nil && !validLegal[*p.LegalReviewStatus] {
		return SourceAdmin{}, fmt.Errorf("%w: legal_review_status %q", ErrInvalid, *p.LegalReviewStatus)
	}
	if p.PollIntervalMin != nil && (*p.PollIntervalMin < 5 || *p.PollIntervalMin > 10080) {
		return SourceAdmin{}, fmt.Errorf("%w: poll_interval_minutes must be 5..10080", ErrInvalid)
	}
	if p.IsEnabled == nil && p.LegalReviewStatus == nil && p.AllowDocumentCopy == nil && p.PollIntervalMin == nil {
		return SourceAdmin{}, fmt.Errorf("%w: no fields to change", ErrInvalid)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return SourceAdmin{}, err
	}
	defer tx.Rollback(ctx)

	var id, currentLegal string
	var currentEnabled, currentCopy bool
	var currentPoll int
	if err := tx.QueryRow(ctx, `
		SELECT id::text, legal_review_status::text, is_enabled, allow_document_copy,
		       poll_interval_minutes
		FROM tender_sources WHERE code = $1 FOR UPDATE`, code).Scan(
		&id, &currentLegal, &currentEnabled, &currentCopy, &currentPoll); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SourceAdmin{}, ErrNotFound
		}
		return SourceAdmin{}, err
	}

	changes := map[string]any{}
	if p.IsEnabled != nil && *p.IsEnabled != currentEnabled {
		changes["is_enabled"] = map[string]any{"from": currentEnabled, "to": *p.IsEnabled}
	}
	if p.LegalReviewStatus != nil && *p.LegalReviewStatus != currentLegal {
		changes["legal_review_status"] = map[string]any{"from": currentLegal, "to": *p.LegalReviewStatus}
	}
	if p.AllowDocumentCopy != nil && *p.AllowDocumentCopy != currentCopy {
		changes["allow_document_copy"] = map[string]any{"from": currentCopy, "to": *p.AllowDocumentCopy}
	}
	if p.PollIntervalMin != nil && *p.PollIntervalMin != currentPoll {
		changes["poll_interval_minutes"] = map[string]any{"from": currentPoll, "to": *p.PollIntervalMin}
	}
	if len(changes) == 0 {
		// Idempotent by design: a UI that re-sends the same value is not an error.
		return r.sourceByCode(ctx, code)
	}

	// Approving or rejecting a source must record who did it and when (§3).
	if p.LegalReviewStatus != nil {
		_, err = tx.Exec(ctx, `
			UPDATE tender_sources SET
				legal_review_status = $2::legal_review_status,
				legal_reviewed_at = now(),
				legal_reviewed_by = COALESCE($3::uuid, legal_reviewed_by),
				legal_notes = COALESCE(NULLIF($4, ''), legal_notes)
			WHERE code = $1`, code, *p.LegalReviewStatus, nullIfEmpty(actor.ActorID), p.Note)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE tender_sources SET
				is_enabled = COALESCE($2, is_enabled),
				allow_document_copy = COALESCE($3, allow_document_copy),
				poll_interval_minutes = COALESCE($4, poll_interval_minutes)
			WHERE code = $1`, code, p.IsEnabled, p.AllowDocumentCopy, p.PollIntervalMin)
	}
	if err != nil {
		return SourceAdmin{}, fmt.Errorf("patch source: %w", err)
	}
	// A second UPDATE for the non-legal fields keeps the two concerns readable.
	if p.LegalReviewStatus != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE tender_sources SET
				is_enabled = COALESCE($2, is_enabled),
				allow_document_copy = COALESCE($3, allow_document_copy),
				poll_interval_minutes = COALESCE($4, poll_interval_minutes)
			WHERE code = $1`, code, p.IsEnabled, p.AllowDocumentCopy, p.PollIntervalMin); err != nil {
			return SourceAdmin{}, fmt.Errorf("patch source fields: %w", err)
		}
	}

	actor.Action = "source.update"
	actor.EntityType = "tender_source"
	actor.EntityID = id
	actor.Changes = changes
	if p.Note != "" {
		actor.Changes["note"] = p.Note
	}
	if err := audit(ctx, tx, actor); err != nil {
		return SourceAdmin{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SourceAdmin{}, err
	}
	return r.sourceByCode(ctx, code)
}

func (r *Repo) sourceByCode(ctx context.Context, code string) (SourceAdmin, error) {
	all, err := r.ListSources(ctx)
	if err != nil {
		return SourceAdmin{}, err
	}
	for _, s := range all {
		if s.Code == code {
			return s, nil
		}
	}
	return SourceAdmin{}, ErrNotFound
}

// ---------------------------------------------------------------------------
// Manual sync
// ---------------------------------------------------------------------------

// RequestSync queues a source for the next worker pass. Duplicate requests
// collapse into one: an operator pressing the button three times should not
// cause three crawls.
func (r *Repo) RequestSync(ctx context.Context, code, reason string, actor AuditEntry) (string, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var sourceID string
	if err := tx.QueryRow(ctx,
		`SELECT id::text FROM tender_sources WHERE code = $1`, code).Scan(&sourceID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}

	var existing string
	err = tx.QueryRow(ctx, `
		SELECT id::text FROM sync_requests
		WHERE source_id = $1 AND status = 'queued' LIMIT 1`, sourceID).Scan(&existing)
	var requestID string
	switch {
	case err == nil:
		requestID = existing // already queued
	case errors.Is(err, pgx.ErrNoRows):
		if err := tx.QueryRow(ctx, `
			INSERT INTO sync_requests (source_id, requested_by, reason)
			VALUES ($1, $2, NULLIF($3, '')) RETURNING id::text`,
			sourceID, nullIfEmpty(actor.ActorID), reason).Scan(&requestID); err != nil {
			return "", fmt.Errorf("queue sync request: %w", err)
		}
	default:
		return "", err
	}

	actor.Action = "source.sync_requested"
	actor.EntityType = "tender_source"
	actor.EntityID = sourceID
	actor.Changes = map[string]any{"reason": reason, "request_id": requestID}
	if err := audit(ctx, tx, actor); err != nil {
		return "", err
	}
	return requestID, tx.Commit(ctx)
}

// ConsumeSyncRequests marks queued requests for a source as consumed and
// reports how many were waiting. The worker calls this before syncing.
func (r *Repo) ConsumeSyncRequests(ctx context.Context, sourceID string) (int, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE sync_requests SET status = 'consumed', consumed_at = now()
		WHERE source_id = $1 AND status = 'queued'`, sourceID)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// ---------------------------------------------------------------------------
// Sync logs
// ---------------------------------------------------------------------------

// SyncLog is one run of one job.
type SyncLog struct {
	ID          string         `json:"id"`
	SourceCode  string         `json:"source_code"`
	JobType     string         `json:"job_type"`
	Status      string         `json:"status"`
	StartedAt   time.Time      `json:"started_at"`
	FinishedAt  *time.Time     `json:"finished_at,omitempty"`
	Fetched     int            `json:"items_fetched"`
	Created     int            `json:"items_created"`
	Updated     int            `json:"items_updated"`
	Skipped     int            `json:"items_skipped"`
	Failed      int            `json:"items_failed"`
	Error       *string        `json:"error_message,omitempty"`
	Metadata    map[string]any `json:"metadata"`
	DurationSec *float64       `json:"duration_seconds,omitempty"`
}

func (r *Repo) ListSyncLogs(ctx context.Context, sourceCode string, limit int) ([]SyncLog, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.pool.Query(ctx, `
		SELECT l.id::text, s.code, l.job_type, l.status, l.started_at, l.finished_at,
		       l.items_fetched, l.items_created, l.items_updated, l.items_skipped,
		       l.items_failed, l.error_message, l.metadata
		FROM source_sync_logs l
		JOIN tender_sources s ON s.id = l.source_id
		WHERE ($1 = '' OR s.code = $1)
		ORDER BY l.started_at DESC
		LIMIT $2`, sourceCode, limit)
	if err != nil {
		return nil, fmt.Errorf("list sync logs: %w", err)
	}
	defer rows.Close()
	out := []SyncLog{}
	for rows.Next() {
		var l SyncLog
		var meta []byte
		if err := rows.Scan(&l.ID, &l.SourceCode, &l.JobType, &l.Status, &l.StartedAt,
			&l.FinishedAt, &l.Fetched, &l.Created, &l.Updated, &l.Skipped, &l.Failed,
			&l.Error, &meta); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(meta, &l.Metadata)
		if l.Metadata == nil {
			l.Metadata = map[string]any{}
		}
		if l.FinishedAt != nil {
			d := l.FinishedAt.Sub(l.StartedAt).Seconds()
			l.DurationSec = &d
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func nullIfEmpty(v string) any {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}
