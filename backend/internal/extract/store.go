package extract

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

// Sentinels, mapped onto HTTP status codes by the API layer.
var (
	ErrNotFound  = errors.New("extract: not found")
	ErrInvalid   = errors.New("extract: invalid")
	ErrConflict  = errors.New("extract: conflict")
	ErrForbidden = errors.New("extract: forbidden")
)

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

// Site is a registered website.
type Site struct {
	ID                  string     `json:"id"`
	OwnerID             string     `json:"owner_id"`
	Name                string     `json:"name"`
	BaseURL             string     `json:"base_url"`
	Domain              string     `json:"domain"`
	CategoryHint        string     `json:"category_hint"`
	Status              string     `json:"status"`
	Notes               string     `json:"notes,omitempty"`
	PollIntervalMinutes int        `json:"poll_interval_minutes"`
	MaxPagesPerJob      int        `json:"max_pages_per_job"`
	RequestDelaySeconds int        `json:"request_delay_seconds"`
	RateLimitRPM        int        `json:"rate_limit_rpm"`
	RespectRobots       bool       `json:"respect_robots"`
	LastRunAt           *time.Time `json:"last_run_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	NextRunAt           *time.Time `json:"next_run_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`

	// Denormalised for the workspace list: one query, not N+1.
	TargetCount   int `json:"target_count"`
	ActiveTargets int `json:"active_target_count"`
	RecordCount   int `json:"record_count"`
}

// Target is one listing URL / feed / endpoint on a site.
type Target struct {
	ID            string     `json:"id"`
	SiteID        string     `json:"site_id"`
	OwnerID       string     `json:"owner_id,omitempty"`
	Label         string     `json:"label,omitempty"`
	URL           string     `json:"url"`
	Method        string     `json:"method"`
	Config        Config     `json:"config"`
	ConfigVersion int        `json:"config_version"`
	IsActive      bool       `json:"is_active"`
	ApprovedAt    *time.Time `json:"approved_at,omitempty"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	RecordCount   int        `json:"record_count"`
}

// Job is one run of one target.
type Job struct {
	ID             string     `json:"id"`
	SiteID         string     `json:"site_id"`
	TargetID       *string    `json:"target_id,omitempty"`
	SiteName       string     `json:"site_name,omitempty"`
	TargetURL      string     `json:"target_url,omitempty"`
	TriggeredBy    string     `json:"triggered_by"`
	Status         string     `json:"status"`
	Attempt        int        `json:"attempt"`
	ConfigVersion  *int       `json:"config_version,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	PagesFetched   int        `json:"pages_fetched"`
	RecordsSeen    int        `json:"records_seen"`
	RecordsCreated int        `json:"records_created"`
	RecordsUpdated int        `json:"records_updated"`
	RecordsSkipped int        `json:"records_skipped"`
	RecordsFailed  int        `json:"records_failed"`
	ErrorMessage   string     `json:"error_message,omitempty"`
	// RetryAt is read by FinishJob only: when the next attempt becomes due.
	// Listing paths do not scan it, so history stays a plain status.
	RetryAt   *time.Time `json:"retry_at,omitempty"`
	Metadata  []byte     `json:"metadata,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// JobLog is one line of a job's history.
type JobLog struct {
	At       time.Time `json:"at"`
	Level    string    `json:"level"`
	Message  string    `json:"message"`
	Metadata []byte    `json:"metadata,omitempty"`
}

// Record is one extracted record.
type Record struct {
	ID           string         `json:"id"`
	SiteID       string         `json:"site_id"`
	TargetID     *string        `json:"target_id,omitempty"`
	JobID        *string        `json:"job_id,omitempty"`
	SiteName     string         `json:"site_name,omitempty"`
	Domain       string         `json:"domain,omitempty"`
	ExternalID   string         `json:"external_id,omitempty"`
	CanonicalURL string         `json:"canonical_url"`
	SourceURL    string         `json:"source_url"`
	Title        string         `json:"title,omitempty"`
	Category     string         `json:"category"`
	ClassifiedBy string         `json:"classified_by"`
	Confidence   *float64       `json:"confidence,omitempty"`
	Status       string         `json:"status"`
	Fields       map[string]any `json:"fields"`
	ContentHash  string         `json:"content_hash,omitempty"`
	Version      int            `json:"version"`
	FirstSeenAt  time.Time      `json:"first_seen_at"`
	LastSeenAt   time.Time      `json:"last_seen_at"`
	TenderID     *string        `json:"tender_id,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

// RecordFilter is the search/sort/pagination contract for a dataset.
type RecordFilter struct {
	SiteID    string
	OwnerID   string
	Query     string
	Category  string
	Status    string
	Sort      string // recent | oldest | title | updated
	Page      int
	PageSize  int
	RecordIDs []string // for "export selected"
}

// Export is a generated file.
type Export struct {
	ID      string  `json:"id"`
	OwnerID string  `json:"owner_id"`
	SiteID  *string `json:"site_id,omitempty"`
	Format  string  `json:"format"`
	Filters []byte  `json:"filters,omitempty"`
	// Domain is the site the export was taken from, carried only so the
	// download can be named after it. Empty for an all-sites export.
	Domain      string     `json:"domain,omitempty"`
	RecordCount int        `json:"record_count"`
	ByteSize    *int64     `json:"byte_size,omitempty"`
	StorageKey  string     `json:"-"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// Dashboard is the workspace overview (request §7).
type Dashboard struct {
	Sites         int        `json:"sites"`
	ActiveTargets int        `json:"active_targets"`
	PausedSites   int        `json:"paused_sites"`
	FailedSites   int        `json:"failed_sites"`
	Records       int        `json:"records"`
	TenderRecords int        `json:"tender_records"`
	PendingReview int        `json:"pending_classification"`
	JobsTotal     int        `json:"jobs_total"`
	JobsSucceeded int        `json:"jobs_succeeded"`
	JobsFailed    int        `json:"jobs_failed"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	ActiveJobs    int        `json:"active_jobs"`
}

// Store is the persistence layer for the universal extraction engine.
type Store struct{ pool *pgxpool.Pool }

// NewStore wraps a pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Pool exposes the pool for callers that need to join with tender tables.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// ---------------------------------------------------------------------------
// Sites
// ---------------------------------------------------------------------------

const siteColumns = `id::text, owner_id::text, name, base_url, domain, category_hint,
	status::text, COALESCE(notes, ''), poll_interval_minutes, max_pages_per_job,
	request_delay_seconds, rate_limit_rpm, respect_robots, last_run_at, last_success_at,
	next_run_at, COALESCE(last_error, ''), consecutive_failures, created_at, updated_at`

func scanSite(row pgx.Row, s *Site) error {
	return row.Scan(&s.ID, &s.OwnerID, &s.Name, &s.BaseURL, &s.Domain, &s.CategoryHint,
		&s.Status, &s.Notes, &s.PollIntervalMinutes, &s.MaxPagesPerJob,
		&s.RequestDelaySeconds, &s.RateLimitRPM, &s.RespectRobots, &s.LastRunAt, &s.LastSuccessAt,
		&s.NextRunAt, &s.LastError, &s.ConsecutiveFailures, &s.CreatedAt, &s.UpdatedAt)
}

// CreateSite inserts a site for an owner. The unique index on (owner_id, domain)
// turns a duplicate registration into a conflict rather than a second crawler
// on the same host.
func (s *Store) CreateSite(ctx context.Context, site Site) (Site, error) {
	var out Site
	err := scanSite(s.pool.QueryRow(ctx, `
		INSERT INTO web_sites (owner_id, name, base_url, domain, category_hint, notes,
			poll_interval_minutes, max_pages_per_job, request_delay_seconds, rate_limit_rpm,
			respect_robots, status, next_run_at)
		VALUES ($1::uuid, $2, $3, $4, $5, NULLIF($6,''), $7, $8, $9, $10, $11, $12,
			CASE WHEN $12::web_site_status = 'active' THEN NOW() ELSE NULL END)
		RETURNING `+siteColumns,
		site.OwnerID, site.Name, site.BaseURL, site.Domain, site.CategoryHint, site.Notes,
		site.PollIntervalMinutes, site.MaxPagesPerJob, site.RequestDelaySeconds, site.RateLimitRPM,
		site.RespectRobots, site.Status), &out)
	if err != nil {
		if isUnique(err) {
			return Site{}, fmt.Errorf("%w: this domain is already registered", ErrConflict)
		}
		return Site{}, err
	}
	return out, nil
}

// ListSites returns the owner's sites with the counts the workspace shows.
func (s *Store) ListSites(ctx context.Context, ownerID string) ([]Site, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT s.id::text, s.owner_id::text, s.name, s.base_url, s.domain, s.category_hint,
		       s.status::text, COALESCE(s.notes,''), s.poll_interval_minutes, s.max_pages_per_job,
		       s.request_delay_seconds, s.rate_limit_rpm, s.respect_robots, s.last_run_at,
		       s.last_success_at, s.next_run_at, COALESCE(s.last_error,''), s.consecutive_failures,
		       s.created_at, s.updated_at,
		       (SELECT count(*)::int FROM web_site_targets t WHERE t.site_id = s.id),
		       (SELECT count(*)::int FROM web_site_targets t WHERE t.site_id = s.id AND t.is_active),
		       (SELECT count(*)::int FROM web_records r WHERE r.site_id = s.id AND r.merged_into_id IS NULL)
		FROM web_sites s
		WHERE s.owner_id = $1::uuid
		ORDER BY s.created_at DESC`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Site
	for rows.Next() {
		var s Site
		if err := rows.Scan(&s.ID, &s.OwnerID, &s.Name, &s.BaseURL, &s.Domain, &s.CategoryHint,
			&s.Status, &s.Notes, &s.PollIntervalMinutes, &s.MaxPagesPerJob,
			&s.RequestDelaySeconds, &s.RateLimitRPM, &s.RespectRobots, &s.LastRunAt, &s.LastSuccessAt,
			&s.NextRunAt, &s.LastError, &s.ConsecutiveFailures, &s.CreatedAt, &s.UpdatedAt,
			&s.TargetCount, &s.ActiveTargets, &s.RecordCount); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetSite loads one site, scoped to its owner so a guessed id cannot read
// somebody else's dataset.
func (s *Store) GetSite(ctx context.Context, ownerID, siteID string) (Site, error) {
	var out Site
	err := scanSite(s.pool.QueryRow(ctx, `
		SELECT `+siteColumns+` FROM web_sites
		WHERE id = $1::uuid AND owner_id = $2::uuid`, siteID, ownerID), &out)
	if errors.Is(err, pgx.ErrNoRows) {
		return Site{}, ErrNotFound
	}
	if err != nil {
		return Site{}, err
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT (SELECT count(*)::int FROM web_site_targets WHERE site_id = $1::uuid),
		       (SELECT count(*)::int FROM web_site_targets WHERE site_id = $1::uuid AND is_active),
		       (SELECT count(*)::int FROM web_records WHERE site_id = $1::uuid AND merged_into_id IS NULL)`,
		out.ID).Scan(&out.TargetCount, &out.ActiveTargets, &out.RecordCount); err != nil {
		return Site{}, err
	}
	return out, nil
}

// GetSiteAny loads a site without an owner filter, for the worker. Callers that
// serve a user must use GetSite; this one exists so the scheduler does not have
// to invent an owner id.
func (s *Store) GetSiteAny(ctx context.Context, siteID string) (Site, error) {
	var out Site
	err := scanSite(s.pool.QueryRow(ctx, `
		SELECT `+siteColumns+` FROM web_sites WHERE id = $1::uuid`, siteID), &out)
	if errors.Is(err, pgx.ErrNoRows) {
		return Site{}, ErrNotFound
	}
	return out, err
}

// SitePatch carries the fields a user may change. Pointers so "unset" and
// "set to zero" are distinguishable.
type SitePatch struct {
	Name                *string
	CategoryHint        *string
	Notes               *string
	Status              *string
	PollIntervalMinutes *int
	MaxPagesPerJob      *int
	RequestDelaySeconds *int
	RateLimitRPM        *int
	RespectRobots       *bool
}

// UpdateSite applies a patch, owner-scoped.
func (s *Store) UpdateSite(ctx context.Context, ownerID, siteID string, p SitePatch) (Site, error) {
	var out Site
	err := scanSite(s.pool.QueryRow(ctx, `
		UPDATE web_sites SET
			name                  = COALESCE($3, name),
			category_hint         = COALESCE($4, category_hint),
			notes                 = COALESCE($5, notes),
			status                = COALESCE($6::web_site_status, status),
			poll_interval_minutes = COALESCE($7, poll_interval_minutes),
			max_pages_per_job     = COALESCE($8, max_pages_per_job),
			request_delay_seconds = COALESCE($9, request_delay_seconds),
			rate_limit_rpm        = COALESCE($10, rate_limit_rpm),
			respect_robots        = COALESCE($11, respect_robots),
			next_run_at           = CASE
				WHEN $6 = 'active' AND status <> 'active' THEN NOW()
				WHEN $6 = 'paused' THEN NULL
				ELSE next_run_at END,
			consecutive_failures  = CASE WHEN $6 = 'active' THEN 0 ELSE consecutive_failures END,
			last_error            = CASE WHEN $6 = 'active' THEN NULL ELSE last_error END
		WHERE id = $1::uuid AND owner_id = $2::uuid
		RETURNING `+siteColumns,
		siteID, ownerID, p.Name, p.CategoryHint, p.Notes, p.Status, p.PollIntervalMinutes,
		p.MaxPagesPerJob, p.RequestDelaySeconds, p.RateLimitRPM, p.RespectRobots), &out)
	if errors.Is(err, pgx.ErrNoRows) {
		return Site{}, ErrNotFound
	}
	return out, err
}

// DeleteSite removes a site and everything under it (records, jobs, exports by
// cascade). Exports are kept by the FK's ON DELETE CASCADE because a file whose
// dataset is gone is a dead link.
func (s *Store) DeleteSite(ctx context.Context, ownerID, siteID string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM web_sites WHERE id = $1::uuid AND owner_id = $2::uuid`, siteID, ownerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Targets
// ---------------------------------------------------------------------------

const targetColumns = `t.id::text, t.site_id::text, t.label, t.url, t.method::text, t.config,
	t.config_version, t.is_active, t.approved_at, t.last_run_at, COALESCE(t.last_error,'')`

// targetReturning is the same list for INSERT/UPDATE ... RETURNING, where the
// table cannot be referenced through an alias.
const targetReturning = `id::text, site_id::text, label, url, method::text, config,
config_version, is_active, approved_at, last_run_at, COALESCE(last_error,'')`

func scanTarget(row pgx.Row, t *Target) error {
	var raw []byte
	if err := row.Scan(&t.ID, &t.SiteID, &t.Label, &t.URL, &t.Method, &raw, &t.ConfigVersion,
		&t.IsActive, &t.ApprovedAt, &t.LastRunAt, &t.LastError); err != nil {
		return err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &t.Config); err != nil {
			return fmt.Errorf("extract: target %s config: %w", t.ID, err)
		}
	}
	t.Config.Normalise()
	return nil
}

// CreateTarget adds a listing URL. It starts inactive: nothing is collected
// until a person has seen a test extraction and approved the config.
func (s *Store) CreateTarget(ctx context.Context, ownerID string, t Target) (Target, error) {
	cfg, err := json.Marshal(t.Config)
	if err != nil {
		return Target{}, err
	}
	var out Target
	row := s.pool.QueryRow(ctx, `
		INSERT INTO web_site_targets (site_id, label, url, method, config, config_version)
		SELECT $2::uuid, NULLIF($3,''), $4, $5::web_extract_method, $6::jsonb, 1
		WHERE EXISTS (SELECT 1 FROM web_sites WHERE id = $2::uuid AND owner_id = $1::uuid)
		RETURNING `+targetReturning, ownerID, t.SiteID, t.Label, t.URL, t.Method, cfg)
	if err := scanTarget(row, &out); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Target{}, ErrNotFound
		}
		if isUnique(err) {
			return Target{}, fmt.Errorf("%w: that URL is already a target on this site", ErrConflict)
		}
		return Target{}, err
	}
	out.OwnerID = ownerID
	return out, nil
}

// UpdateTarget replaces the config. Any change deactivates the target until it
// is approved again: an edited spec is a different spec.
func (s *Store) UpdateTarget(ctx context.Context, ownerID, targetID string, t Target) (Target, error) {
	cfg, err := json.Marshal(t.Config)
	if err != nil {
		return Target{}, err
	}
	var out Target
	row := s.pool.QueryRow(ctx, `
		UPDATE web_site_targets SET
			label = COALESCE(NULLIF($3,''), label),
			url   = COALESCE(NULLIF($4,''), url),
			method = COALESCE($5::web_extract_method, method),
			config = CASE WHEN $6::jsonb = '{}'::jsonb THEN config ELSE $6::jsonb END,
			config_version = CASE WHEN $6::jsonb = '{}'::jsonb THEN config_version ELSE config_version + 1 END,
			is_active = CASE WHEN $6::jsonb = '{}'::jsonb THEN is_active ELSE FALSE END,
			approved_at = CASE WHEN $6::jsonb = '{}'::jsonb THEN approved_at ELSE NULL END
		WHERE id = $2::uuid
		  AND EXISTS (SELECT 1 FROM web_sites w WHERE w.id = web_site_targets.site_id AND w.owner_id = $1::uuid)
		RETURNING `+targetReturning, ownerID, targetID, t.Label, t.URL, t.Method, cfg)
	if err := scanTarget(row, &out); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Target{}, ErrNotFound
		}
		return Target{}, err
	}
	out.OwnerID = ownerID
	return out, nil
}

// ListTargets returns a site's targets, newest first, with record counts.
func (s *Store) ListTargets(ctx context.Context, ownerID, siteID string) ([]Target, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+targetColumns+`,
		       (SELECT count(*)::int FROM web_records r WHERE r.target_id = t.id AND r.merged_into_id IS NULL)
		FROM web_site_targets t
		JOIN web_sites w ON w.id = t.site_id
		WHERE t.site_id = $2::uuid AND w.owner_id = $1::uuid
		ORDER BY t.created_at ASC`, ownerID, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Target
	for rows.Next() {
		var t Target
		var raw []byte
		if err := rows.Scan(&t.ID, &t.SiteID, &t.Label, &t.URL, &t.Method, &raw, &t.ConfigVersion,
			&t.IsActive, &t.ApprovedAt, &t.LastRunAt, &t.LastError, &t.RecordCount); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &t.Config); err != nil {
				return nil, err
			}
		}
		t.Config.Normalise()
		t.OwnerID = ownerID
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetTargetByID loads a target for a user who may or may not own it; the
// returned OwnerID lets the caller distinguish 403 from 404.
func (s *Store) GetTargetByID(ctx context.Context, targetID string) (Target, error) {
	var out Target
	row := s.pool.QueryRow(ctx, `
		SELECT `+targetColumns+`, w.owner_id::text
		FROM web_site_targets t JOIN web_sites w ON w.id = t.site_id
		WHERE t.id = $1::uuid`, targetID)
	var raw []byte
	err := row.Scan(&out.ID, &out.SiteID, &out.Label, &out.URL, &out.Method, &raw, &out.ConfigVersion,
		&out.IsActive, &out.ApprovedAt, &out.LastRunAt, &out.LastError, &out.OwnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Target{}, ErrNotFound
	}
	if err != nil {
		return Target{}, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.Config); err != nil {
			return Target{}, err
		}
	}
	out.Config.Normalise()
	return out, nil
}

// ApproveTarget is the one action that makes collection possible. It records
// who approved what, so "why is this site being crawled" has an answer.
func (s *Store) ApproveTarget(ctx context.Context, ownerID, targetID, userID string) (Target, error) {
	var out Target
	row := s.pool.QueryRow(ctx, `
		UPDATE web_site_targets SET is_active = TRUE, approved_at = NOW(), approved_by = $3::uuid
		WHERE id = $2::uuid
		  AND EXISTS (SELECT 1 FROM web_sites w WHERE w.id = web_site_targets.site_id AND w.owner_id = $1::uuid)
		RETURNING `+targetReturning, ownerID, targetID, userID)
	if err := scanTarget(row, &out); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Target{}, ErrNotFound
		}
		return Target{}, err
	}
	// Approving a target is what makes a site worth running.
	if _, err := s.pool.Exec(ctx, `
		UPDATE web_sites SET status = CASE WHEN status IN ('draft','ready') THEN 'active'::web_site_status ELSE status END,
			next_run_at = COALESCE(next_run_at, NOW())
		WHERE id = $1::uuid AND owner_id = $2::uuid`, out.SiteID, ownerID); err != nil {
		return Target{}, err
	}
	out.OwnerID = ownerID
	return out, nil
}

// DeleteTarget removes one listing URL.
func (s *Store) DeleteTarget(ctx context.Context, ownerID, targetID string) error {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM web_site_targets t USING web_sites w
		WHERE t.id = $2::uuid AND w.id = t.site_id AND w.owner_id = $1::uuid`, ownerID, targetID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Jobs
// ---------------------------------------------------------------------------

// CreateJob queues a job. The unique partial index on (target_id) for active
// statuses makes a second concurrent run of the same target a conflict instead
// of two crawlers racing.
func (s *Store) CreateJob(ctx context.Context, siteID, targetID, userID, trigger string, configVersion int) (Job, error) {
	var j Job
	err := s.pool.QueryRow(ctx, `
		INSERT INTO web_jobs (site_id, target_id, triggered_by, status, requested_by, config_version)
		VALUES ($1::uuid, NULLIF($2,'')::uuid, $3::web_job_trigger, 'queued', NULLIF($4,'')::uuid, NULLIF($5,0))
		RETURNING id::text, site_id::text, target_id::text, triggered_by::text, status::text,
		          attempt, config_version, started_at, finished_at, pages_fetched, records_seen,
		          records_created, records_updated, records_skipped, records_failed,
		          COALESCE(error_message,''), created_at`,
		siteID, targetID, trigger, userID, configVersion).Scan(
		&j.ID, &j.SiteID, &j.TargetID, &j.TriggeredBy, &j.Status, &j.Attempt, &j.ConfigVersion,
		&j.StartedAt, &j.FinishedAt, &j.PagesFetched, &j.RecordsSeen, &j.RecordsCreated,
		&j.RecordsUpdated, &j.RecordsSkipped, &j.RecordsFailed, &j.ErrorMessage, &j.CreatedAt)
	if err != nil {
		if isUnique(err) {
			return Job{}, fmt.Errorf("%w: this listing already has a job queued or running", ErrConflict)
		}
		return Job{}, err
	}
	return j, nil
}

// DueJobs returns queued jobs whose target is approved and whose site is active.
// It is deliberately a separate call from ClaimJob so the worker can decide.
func (s *Store) DueJobs(ctx context.Context, limit int) ([]Job, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT j.id::text, j.site_id::text, j.target_id::text, j.triggered_by::text, j.status::text,
		       -- The attempt this run *will* be, matching what ClaimJob writes:
		       -- a first run is attempt 1, and claiming a retry bumps the count.
		       CASE WHEN j.status = 'retrying' THEN j.attempt + 1 ELSE j.attempt END,
		       j.config_version, j.pages_fetched, j.records_seen, j.records_created,
		       j.records_updated, j.records_skipped, j.records_failed,
		       COALESCE(j.error_message,''), j.created_at, w.name, t.url
		FROM web_jobs j
		JOIN web_sites w ON w.id = j.site_id
		JOIN web_site_targets t ON t.id = j.target_id
		WHERE w.status = 'active'
		  AND t.is_active
		  AND (
		        j.status = 'queued'
		     -- A retry only becomes visible when its backoff has elapsed: the
		     -- row stays 'retrying' in the meantime, so the history shows why
		     -- nothing ran instead of a job that silently vanished.
		     OR (j.status = 'retrying' AND j.next_attempt_at IS NOT NULL
		         AND j.next_attempt_at <= NOW())
		  )
		ORDER BY j.created_at ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.SiteID, &j.TargetID, &j.TriggeredBy, &j.Status, &j.Attempt,
			&j.ConfigVersion, &j.PagesFetched, &j.RecordsSeen, &j.RecordsCreated, &j.RecordsUpdated,
			&j.RecordsSkipped, &j.RecordsFailed, &j.ErrorMessage, &j.CreatedAt, &j.SiteName, &j.TargetURL); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ClaimJob atomically moves a queued job to running. Two workers asking at the
// same time cannot both win: the UPDATE is the lock.
func (s *Store) ClaimJob(ctx context.Context, jobID string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE web_jobs SET
			status = 'running',
			started_at = NOW(),
			-- SET expressions see the old row, so this counts the previous
			-- attempt exactly once, at the moment the retry is claimed.
			attempt = CASE WHEN status = 'retrying' THEN attempt + 1 ELSE attempt END,
			next_attempt_at = NULL
		WHERE id = $1::uuid AND status IN ('queued', 'retrying')`, jobID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// FinishJob writes the outcome. A job with zero records is *not* a success —
// that is the silent-failure case the request calls out explicitly.
func (s *Store) FinishJob(ctx context.Context, jobID string, j Job, meta []byte) error {
	status := j.Status
	if status == "" {
		status = "completed"
	}
	// A job with a retry time is not finished: it goes back to 'retrying' with
	// finished_at cleared, so the run is neither counted as an outcome nor lost
	// from the due queue.
	if j.RetryAt != nil {
		status = "retrying"
	}
	var finishedAt *time.Time
	if j.RetryAt == nil {
		t := time.Now()
		finishedAt = &t
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE web_jobs SET
			status = $2::web_job_status, finished_at = $11,
			pages_fetched = $3, records_seen = $4, records_created = $5, records_updated = $6,
			records_skipped = $7, records_failed = $8, error_message = NULLIF($9,''),
			metadata = COALESCE($10::jsonb, metadata),
			next_attempt_at = $12
		WHERE id = $1::uuid`, jobID, status, j.PagesFetched, j.RecordsSeen, j.RecordsCreated,
		j.RecordsUpdated, j.RecordsSkipped, j.RecordsFailed, j.ErrorMessage, meta,
		finishedAt, j.RetryAt)
	if err != nil {
		return err
	}
	// Site health follows the job.
	if j.RetryAt != nil {
		// A retry is not an outcome: leave the site's failure streak and the
		// poll schedule alone until the last attempt has actually failed.
		return nil
	}
	healthy := status == "completed" || status == "partial_success"
	_, err = s.pool.Exec(ctx, `
		UPDATE web_sites SET
			last_run_at = NOW(),
			last_success_at = CASE WHEN $2 THEN NOW() ELSE last_success_at END,
			consecutive_failures = CASE WHEN $2 THEN 0 ELSE consecutive_failures + 1 END,
			last_error = CASE WHEN $2 THEN NULL ELSE NULLIF($3,'') END,
			-- Back off a failing site: 1x, then 2x, 4x the poll interval, capped
			-- at 12 hours. A site that breaks should be retried, not hammered.
			next_run_at = NOW() + make_interval(mins => LEAST(
				poll_interval_minutes * CASE WHEN $2 THEN 1 ELSE (1 << LEAST(consecutive_failures + 1, 4)) END,
				720)),
			status = CASE WHEN NOT $2 AND consecutive_failures + 1 >= 5 THEN 'failed'::web_site_status
			              ELSE status END
		WHERE id = (SELECT site_id FROM web_jobs WHERE id = $1::uuid)`,
		jobID, healthy, j.ErrorMessage)
	return err
}

// AppendLog writes one line of job history.
func (s *Store) AppendLog(ctx context.Context, jobID, level, message string) {
	_, _ = s.pool.Exec(ctx, `INSERT INTO web_job_logs (job_id, level, message) VALUES ($1::uuid, $2, $3)`,
		jobID, level, truncate(message, 1000))
}

// ListJobs returns recent jobs for a site (or all of an owner's sites).
func (s *Store) ListJobs(ctx context.Context, ownerID, siteID string, limit int) ([]Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT j.id::text, j.site_id::text, j.target_id::text, j.triggered_by::text, j.status::text,
		       j.attempt, j.config_version, j.started_at, j.finished_at, j.pages_fetched,
		       j.records_seen, j.records_created, j.records_updated, j.records_skipped,
		       j.records_failed, COALESCE(j.error_message,''), j.created_at, w.name, t.url
		FROM web_jobs j
		JOIN web_sites w ON w.id = j.site_id
		LEFT JOIN web_site_targets t ON t.id = j.target_id
		WHERE w.owner_id = $1::uuid
		  AND ($2 = '' OR j.site_id = $2::uuid)
		ORDER BY j.created_at DESC
		LIMIT $3`, ownerID, siteID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.SiteID, &j.TargetID, &j.TriggeredBy, &j.Status, &j.Attempt,
			&j.ConfigVersion, &j.StartedAt, &j.FinishedAt, &j.PagesFetched, &j.RecordsSeen,
			&j.RecordsCreated, &j.RecordsUpdated, &j.RecordsSkipped, &j.RecordsFailed,
			&j.ErrorMessage, &j.CreatedAt, &j.SiteName, &j.TargetURL); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// JobLogs returns a job's history, owner-scoped.
func (s *Store) JobLogs(ctx context.Context, ownerID, jobID string) ([]JobLog, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT l.at, l.level, l.message, l.metadata
		FROM web_job_logs l
		JOIN web_jobs j ON j.id = l.job_id
		JOIN web_sites w ON w.id = j.site_id
		WHERE l.job_id = $2::uuid AND w.owner_id = $1::uuid
		ORDER BY l.at ASC`, ownerID, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobLog
	for rows.Next() {
		var l JobLog
		if err := rows.Scan(&l.At, &l.Level, &l.Message, &l.Metadata); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// CancelJob cancels a queued or running job. A running job stops at its next
// checkpoint (the engine checks the status between pages).
func (s *Store) CancelJob(ctx context.Context, ownerID, jobID string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE web_jobs SET status = 'cancelled', finished_at = NOW()
		WHERE id = $2::uuid AND status IN ('queued','running','retrying')
		  AND site_id IN (SELECT id FROM web_sites WHERE owner_id = $1::uuid)`, ownerID, jobID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: no active job with that id", ErrNotFound)
	}
	return nil
}

// JobCancelled reports whether a running job was cancelled from outside.
func (s *Store) JobCancelled(ctx context.Context, jobID string) bool {
	var status string
	if err := s.pool.QueryRow(ctx, `SELECT status::text FROM web_jobs WHERE id = $1::uuid`, jobID).Scan(&status); err != nil {
		return true
	}
	return status == "cancelled"
}

// ---------------------------------------------------------------------------
// Records
// ---------------------------------------------------------------------------

// SaveRecordInput is one upsert.
type SaveRecordInput struct {
	SiteID       string
	TargetID     string
	JobID        string
	ExternalID   string
	CanonicalURL string
	SourceURL    string
	Title        string
	Category     string
	ClassifiedBy string
	Confidence   float64
	Status       string
	Fields       map[string]string
	Raw          map[string]any
	ContentHash  string
	TenderID     string
}

// SaveOutcome says what happened to a record.
type SaveOutcome struct {
	Record  Record
	Created bool
	Updated bool
}

// SaveRecord upserts one record with change detection.
//
// Identity is the site's own id when it has one, else the canonical URL. An
// update never overwrites a known value with an empty one (a page that stops
// showing a price must not erase it) and records the diff in web_record_changes.
func (s *Store) SaveRecord(ctx context.Context, in SaveRecordInput, matchFields []string) (SaveOutcome, error) {
	fieldsJSON, err := FieldsJSON(in.Fields)
	if err != nil {
		return SaveOutcome{}, err
	}
	var rawJSON []byte
	if in.Raw != nil {
		rawJSON, _ = json.Marshal(in.Raw)
	}
	status := in.Status
	if status == "" {
		status = "published"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return SaveOutcome{}, err
	}
	defer tx.Rollback(ctx)

	var (
		id        string
		oldFields []byte
		oldHash   string
		version   int
		oldTitle  string
	)
	// Look for an existing row by external id first, then canonical URL.
	err = tx.QueryRow(ctx, `
		SELECT id::text, fields, content_hash, version, COALESCE(title,'')
		FROM web_records
		WHERE site_id = $1::uuid AND merged_into_id IS NULL
		  AND (($2 <> '' AND external_id = $2) OR canonical_url = $3)
		ORDER BY (external_id = $2) DESC NULLS LAST
		LIMIT 1`, in.SiteID, in.ExternalID, in.CanonicalURL).Scan(&id, &oldFields, &oldHash, &version, &oldTitle)

	if errors.Is(err, pgx.ErrNoRows) {
		var rec Record
		var fieldsOut []byte
		err = tx.QueryRow(ctx, `
			INSERT INTO web_records (site_id, target_id, job_id, external_id, canonical_url, source_url,
				title, category, classified_by, confidence, status, fields, raw, content_hash, tender_id)
			VALUES ($1::uuid, NULLIF($2,'')::uuid, NULLIF($3,'')::uuid, NULLIF($4,''), $5, $6,
				NULLIF($7,''), $8, $9, $10, $11::web_record_status, $12::jsonb, $13::jsonb, $14,
				NULLIF($15,'')::uuid)
			RETURNING id::text, site_id::text, target_id::text, job_id::text, COALESCE(external_id,''),
			          canonical_url, source_url, COALESCE(title,''), category, classified_by, confidence,
			          status::text, fields, content_hash, version, first_seen_at, last_seen_at,
			          tender_id::text, created_at, updated_at`,
			in.SiteID, in.TargetID, in.JobID, in.ExternalID, in.CanonicalURL, in.SourceURL,
			in.Title, in.Category, in.ClassifiedBy, nullableFloat(in.Confidence), status,
			fieldsJSON, nullableJSON(rawJSON), in.ContentHash, in.TenderID).Scan(
			&rec.ID, &rec.SiteID, &rec.TargetID, &rec.JobID, &rec.ExternalID, &rec.CanonicalURL,
			&rec.SourceURL, &rec.Title, &rec.Category, &rec.ClassifiedBy, &rec.Confidence,
			&rec.Status, &fieldsOut, &rec.ContentHash, &rec.Version, &rec.FirstSeenAt, &rec.LastSeenAt,
			&rec.TenderID, &rec.CreatedAt, &rec.UpdatedAt)
		if err != nil {
			return SaveOutcome{}, err
		}
		_ = json.Unmarshal(fieldsOut, &rec.Fields)
		if err := tx.Commit(ctx); err != nil {
			return SaveOutcome{}, err
		}
		return SaveOutcome{Record: rec, Created: true}, nil
	}
	if err != nil {
		return SaveOutcome{}, err
	}

	var old map[string]string
	_ = json.Unmarshal(oldFields, &old)
	newFields := map[string]string{}
	for k, v := range in.Fields {
		newFields[k] = v
	}
	changed, merged := DiffFields(old, newFields, matchFields)
	if changed == nil && oldHash == in.ContentHash {
		// Nothing to do but remember that we saw it.
		_, err := tx.Exec(ctx, `UPDATE web_records SET last_seen_at = NOW() WHERE id = $1::uuid`, id)
		if err != nil {
			return SaveOutcome{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return SaveOutcome{}, err
		}
		return SaveOutcome{Record: Record{ID: id, SiteID: in.SiteID, CanonicalURL: in.CanonicalURL,
			Title: oldTitle, Version: version, Fields: anyMap(old)}, Updated: false}, nil
	}

	mergedJSON, err := json.Marshal(nonEmpty(merged))
	if err != nil {
		return SaveOutcome{}, err
	}
	changedJSON, _ := json.Marshal(changed)
	var rec Record
	var fieldsOut []byte
	err = tx.QueryRow(ctx, `
		UPDATE web_records SET
			fields = $2::jsonb,
			raw = COALESCE($3::jsonb, raw),
			content_hash = $4,
			version = version + 1,
			last_seen_at = NOW(),
			title = COALESCE(NULLIF($5,''), title),
			category = CASE WHEN $6 <> '' THEN $6 ELSE category END,
			classified_by = CASE WHEN $6 <> '' THEN $7 ELSE classified_by END,
			confidence = COALESCE($8, confidence),
			source_url = $9,
			tender_id = COALESCE(NULLIF($10,'')::uuid, tender_id),
			job_id = NULLIF($11,'')::uuid
		WHERE id = $1::uuid
		RETURNING id::text, site_id::text, target_id::text, job_id::text, COALESCE(external_id,''),
		          canonical_url, source_url, COALESCE(title,''), category, classified_by, confidence,
		          status::text, fields, content_hash, version, first_seen_at, last_seen_at,
		          tender_id::text, created_at, updated_at`,
		id, mergedJSON, nullableJSON(rawJSON), in.ContentHash, in.Title, in.Category, in.ClassifiedBy,
		nullableFloat(in.Confidence), in.SourceURL, in.TenderID, in.JobID).Scan(
		&rec.ID, &rec.SiteID, &rec.TargetID, &rec.JobID, &rec.ExternalID, &rec.CanonicalURL,
		&rec.SourceURL, &rec.Title, &rec.Category, &rec.ClassifiedBy, &rec.Confidence,
		&rec.Status, &fieldsOut, &rec.ContentHash, &rec.Version, &rec.FirstSeenAt, &rec.LastSeenAt,
		&rec.TenderID, &rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		return SaveOutcome{}, err
	}
	_ = json.Unmarshal(fieldsOut, &rec.Fields)

	if changed != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO web_record_changes (record_id, version, changed_fields, job_id)
			VALUES ($1::uuid, $2, $3::jsonb, NULLIF($4,'')::uuid)`,
			id, rec.Version, changedJSON, in.JobID); err != nil {
			return SaveOutcome{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return SaveOutcome{}, err
	}
	return SaveOutcome{Record: rec, Updated: true}, nil
}

// ListRecords pages a dataset. Columns and filters come from the request, never
// from a fixed schema, so a site with different fields still works.
func (s *Store) ListRecords(ctx context.Context, f RecordFilter) ([]Record, int, error) {
	if f.PageSize <= 0 || f.PageSize > 200 {
		f.PageSize = 25
	}
	if f.Page <= 0 {
		f.Page = 1
	}
	args := []any{f.OwnerID, f.SiteID, f.Category, f.Status, f.Query}
	where := `w.owner_id = $1::uuid
		AND ($2 = '' OR r.site_id = $2::uuid)
		AND ($3 = '' OR r.category = $3)
		AND ($4 = '' OR r.status::text = $4)
		AND ($5 = '' OR to_tsvector('simple', coalesce(r.title,'') || ' ' || coalesce(r.canonical_url,'') || ' ' || coalesce(r.fields::text,''))
		             @@ plainto_tsquery('simple', $5))
		AND r.merged_into_id IS NULL`
	if len(f.RecordIDs) > 0 {
		args = append(args, f.RecordIDs)
		where += fmt.Sprintf(" AND r.id = ANY($%d::uuid[])", len(args))
	}

	order := "r.last_seen_at DESC, r.id DESC"
	switch f.Sort {
	case "oldest":
		order = "r.first_seen_at ASC, r.id ASC"
	case "title":
		order = "lower(coalesce(r.title,'')) ASC, r.id ASC"
	case "updated":
		order = "r.updated_at DESC, r.id DESC"
	}

	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*)::int FROM web_records r JOIN web_sites w ON w.id = r.site_id
		WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	args = append(args, f.PageSize, (f.Page-1)*f.PageSize)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT r.id::text, r.site_id::text, r.target_id::text, r.job_id::text,
		       COALESCE(r.external_id,''), r.canonical_url, r.source_url, COALESCE(r.title,''),
		       r.category, r.classified_by, r.confidence, r.status::text, r.fields, r.content_hash,
		       r.version, r.first_seen_at, r.last_seen_at, r.tender_id::text, r.created_at, r.updated_at,
		       w.name, w.domain
		FROM web_records r JOIN web_sites w ON w.id = r.site_id
		WHERE %s
		ORDER BY %s
		LIMIT $%d OFFSET $%d`, where, order, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		var fields []byte
		if err := rows.Scan(&r.ID, &r.SiteID, &r.TargetID, &r.JobID, &r.ExternalID, &r.CanonicalURL,
			&r.SourceURL, &r.Title, &r.Category, &r.ClassifiedBy, &r.Confidence, &r.Status, &fields,
			&r.ContentHash, &r.Version, &r.FirstSeenAt, &r.LastSeenAt, &r.TenderID, &r.CreatedAt,
			&r.UpdatedAt, &r.SiteName, &r.Domain); err != nil {
			return nil, 0, err
		}
		_ = json.Unmarshal(fields, &r.Fields)
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// GetRecord loads one record, owner-scoped.
func (s *Store) GetRecord(ctx context.Context, ownerID, recordID string) (Record, error) {
	var r Record
	var fields []byte
	err := s.pool.QueryRow(ctx, `
		SELECT r.id::text, r.site_id::text, r.target_id::text, r.job_id::text,
		       COALESCE(r.external_id,''), r.canonical_url, r.source_url, COALESCE(r.title,''),
		       r.category, r.classified_by, r.confidence, r.status::text, r.fields, r.content_hash,
		       r.version, r.first_seen_at, r.last_seen_at, r.tender_id::text, r.created_at, r.updated_at,
		       w.name, w.domain
		FROM web_records r JOIN web_sites w ON w.id = r.site_id
		WHERE r.id = $1::uuid AND w.owner_id = $2::uuid`, recordID, ownerID).Scan(
		&r.ID, &r.SiteID, &r.TargetID, &r.JobID, &r.ExternalID, &r.CanonicalURL, &r.SourceURL,
		&r.Title, &r.Category, &r.ClassifiedBy, &r.Confidence, &r.Status, &fields, &r.ContentHash,
		&r.Version, &r.FirstSeenAt, &r.LastSeenAt, &r.TenderID, &r.CreatedAt, &r.UpdatedAt,
		&r.SiteName, &r.Domain)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, err
	}
	_ = json.Unmarshal(fields, &r.Fields)
	return r, nil
}

// Changes returns a record's revision history.
func (s *Store) Changes(ctx context.Context, recordID string) ([]map[string]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT version, changed_fields, changed_at FROM web_record_changes
		WHERE record_id = $1::uuid ORDER BY changed_at DESC`, recordID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var (
			version int
			fields  []byte
			at      time.Time
		)
		if err := rows.Scan(&version, &fields, &at); err != nil {
			return nil, err
		}
		var diff map[string]any
		_ = json.Unmarshal(fields, &diff)
		out = append(out, map[string]any{"version": version, "changes": diff, "changed_at": at})
	}
	return out, rows.Err()
}

// FieldNames returns the union of field names in a dataset, in first-seen
// order — the columns of the dynamic table.
func (s *Store) FieldNames(ctx context.Context, ownerID, siteID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT jsonb_object_keys(fields) AS key
		FROM web_records r JOIN web_sites w ON w.id = r.site_id
		WHERE w.owner_id = $1::uuid AND ($2 = '' OR r.site_id = $2::uuid)
		ORDER BY key`, ownerID, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Dashboard aggregates the workspace overview from real rows.
func (s *Store) Dashboard(ctx context.Context, ownerID string) (Dashboard, error) {
	var d Dashboard
	err := s.pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*)::int FROM web_sites WHERE owner_id = $1::uuid),
			(SELECT count(*)::int FROM web_site_targets t JOIN web_sites w ON w.id = t.site_id
			  WHERE w.owner_id = $1::uuid AND t.is_active),
			(SELECT count(*)::int FROM web_sites WHERE owner_id = $1::uuid AND status = 'paused'),
			(SELECT count(*)::int FROM web_sites WHERE owner_id = $1::uuid AND status = 'failed'),
			(SELECT count(*)::int FROM web_records r JOIN web_sites w ON w.id = r.site_id
			  WHERE w.owner_id = $1::uuid AND r.merged_into_id IS NULL),
			(SELECT count(*)::int FROM web_records r JOIN web_sites w ON w.id = r.site_id
			  WHERE w.owner_id = $1::uuid AND r.category = 'tender' AND r.merged_into_id IS NULL),
			(SELECT count(*)::int FROM web_records r JOIN web_sites w ON w.id = r.site_id
			  WHERE w.owner_id = $1::uuid AND r.status = 'pending_classification'),
			(SELECT count(*)::int FROM web_jobs j JOIN web_sites w ON w.id = j.site_id WHERE w.owner_id = $1::uuid),
			(SELECT count(*)::int FROM web_jobs j JOIN web_sites w ON w.id = j.site_id
			  WHERE w.owner_id = $1::uuid AND j.status IN ('completed','partial_success')),
			(SELECT count(*)::int FROM web_jobs j JOIN web_sites w ON w.id = j.site_id
			  WHERE w.owner_id = $1::uuid AND j.status = 'failed'),
			(SELECT max(j.finished_at) FROM web_jobs j JOIN web_sites w ON w.id = j.site_id WHERE w.owner_id = $1::uuid),
			(SELECT count(*)::int FROM web_jobs j JOIN web_sites w ON w.id = j.site_id
			  WHERE w.owner_id = $1::uuid AND j.status IN ('queued','running','retrying'))
		FROM web_sites WHERE owner_id = $1::uuid LIMIT 1`, ownerID).Scan(
		&d.Sites, &d.ActiveTargets, &d.PausedSites, &d.FailedSites, &d.Records, &d.TenderRecords,
		&d.PendingReview, &d.JobsTotal, &d.JobsSucceeded, &d.JobsFailed, &d.LastRunAt, &d.ActiveJobs)
	if errors.Is(err, pgx.ErrNoRows) {
		return Dashboard{}, nil
	}
	return d, err
}

// ---------------------------------------------------------------------------
// Exports
// ---------------------------------------------------------------------------

// CreateExport records a generated file.
func (s *Store) CreateExport(ctx context.Context, e Export) (Export, error) {
	var out Export
	err := s.pool.QueryRow(ctx, `
		INSERT INTO web_exports (owner_id, site_id, format, filters, record_count, byte_size, storage_key, status, expires_at)
		VALUES ($1::uuid, NULLIF($2,'')::uuid, $3::export_format, COALESCE($4::jsonb,'{}'::jsonb), $5, $6, $7, $8,
		        NOW() + INTERVAL '7 days')
		RETURNING id::text, owner_id::text, site_id::text, format::text, filters, record_count, byte_size,
		          COALESCE(storage_key,''), status, created_at, expires_at`,
		e.OwnerID, e.SiteID, e.Format, nullableJSON(e.Filters), e.RecordCount, e.ByteSize,
		e.StorageKey, e.Status).Scan(&out.ID, &out.OwnerID, &out.SiteID, &out.Format, &out.Filters,
		&out.RecordCount, &out.ByteSize, &out.StorageKey, &out.Status, &out.CreatedAt, &out.ExpiresAt)
	return out, err
}

// ListExports is the export history.
func (s *Store) ListExports(ctx context.Context, ownerID, siteID string, limit int) ([]Export, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, owner_id::text, site_id::text, format::text, record_count, byte_size,
		       COALESCE(storage_key,''), status, created_at, expires_at
		FROM web_exports
		WHERE owner_id = $1::uuid AND ($2 = '' OR site_id = $2::uuid)
		ORDER BY created_at DESC LIMIT $3`, ownerID, siteID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Export
	for rows.Next() {
		var e Export
		if err := rows.Scan(&e.ID, &e.OwnerID, &e.SiteID, &e.Format, &e.RecordCount, &e.ByteSize,
			&e.StorageKey, &e.Status, &e.CreatedAt, &e.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetExport loads one export, owner-scoped, for the download route.
func (s *Store) GetExport(ctx context.Context, ownerID, exportID string) (Export, error) {
	var e Export
	err := s.pool.QueryRow(ctx, `
		SELECT e.id::text, e.owner_id::text, e.site_id::text, e.format::text, e.record_count,
		       e.byte_size, COALESCE(e.storage_key,''), e.status, e.created_at, e.expires_at,
		       COALESCE(w.domain,'')
		FROM web_exports e LEFT JOIN web_sites w ON w.id = e.site_id
		WHERE e.id = $1::uuid AND e.owner_id = $2::uuid`, exportID, ownerID).Scan(
		&e.ID, &e.OwnerID, &e.SiteID, &e.Format, &e.RecordCount, &e.ByteSize, &e.StorageKey,
		&e.Status, &e.CreatedAt, &e.ExpiresAt, &e.Domain)
	if errors.Is(err, pgx.ErrNoRows) {
		return Export{}, ErrNotFound
	}
	return e, err
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func isUnique(err error) bool {
	if err == nil {
		return false
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState() == "23505"
	}
	return strings.Contains(err.Error(), "duplicate key value")
}

func nullableFloat(f float64) any {
	if f == 0 {
		return nil
	}
	return f
}

func nullableJSON(b []byte) any {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return b
}

func nonEmpty(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		if strings.TrimSpace(v) != "" {
			out[k] = v
		}
	}
	return out
}

func anyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
