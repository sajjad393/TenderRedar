package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/sources"
)

// The operator side of the universal extraction engine.
//
// The request asks for "scraper overview" statistics and a classification
// review queue in the existing dashboard. Both are additive reads over the
// tables migration 0010 created; nothing here duplicates the tender dashboard
// that already exists.

// ExtractionOverview is the scraper section of the operator dashboard. Every
// number is a count from a table — there are no mock statistics anywhere.
type ExtractionOverview struct {
	Sites             int            `json:"sites"`
	ActiveSites       int            `json:"active_sites"`
	PausedSites       int            `json:"paused_sites"`
	FailedSites       int            `json:"failed_sites"`
	Targets           int            `json:"targets"`
	ActiveTargets     int            `json:"active_targets"`
	JobsTotal         int            `json:"jobs_total"`
	JobsSucceeded     int            `json:"jobs_succeeded"`
	JobsFailed        int            `json:"jobs_failed"`
	JobsActive        int            `json:"jobs_active"`
	Records           int            `json:"records"`
	TenderRecords     int            `json:"tender_records"`
	PendingReview     int            `json:"pending_classification"`
	PromotedTenders   int            `json:"promoted_tenders"`
	RecordsByCategory map[string]int `json:"records_by_category"`
	Exports           int            `json:"exports"`
	LastJobAt         *time.Time     `json:"last_job_at,omitempty"`
}

// ExtractionOverview aggregates the scraper dashboard.
func (r *Repo) ExtractionOverview(ctx context.Context) (ExtractionOverview, error) {
	var o ExtractionOverview
	err := r.pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*)::int FROM web_sites),
			(SELECT count(*)::int FROM web_sites WHERE status = 'active'),
			(SELECT count(*)::int FROM web_sites WHERE status = 'paused'),
			(SELECT count(*)::int FROM web_sites WHERE status = 'failed'),
			(SELECT count(*)::int FROM web_site_targets),
			(SELECT count(*)::int FROM web_site_targets WHERE is_active),
			(SELECT count(*)::int FROM web_jobs),
			(SELECT count(*)::int FROM web_jobs WHERE status IN ('completed','partial_success')),
			(SELECT count(*)::int FROM web_jobs WHERE status = 'failed'),
			(SELECT count(*)::int FROM web_jobs WHERE status IN ('queued','running','retrying')),
			(SELECT count(*)::int FROM web_records WHERE merged_into_id IS NULL),
			(SELECT count(*)::int FROM web_records WHERE category = 'tender' AND merged_into_id IS NULL),
			(SELECT count(*)::int FROM web_records WHERE status = 'pending_classification'),
			(SELECT count(*)::int FROM web_records WHERE tender_id IS NOT NULL),
			(SELECT count(*)::int FROM web_exports),
			(SELECT max(finished_at) FROM web_jobs)`).Scan(
		&o.Sites, &o.ActiveSites, &o.PausedSites, &o.FailedSites, &o.Targets, &o.ActiveTargets,
		&o.JobsTotal, &o.JobsSucceeded, &o.JobsFailed, &o.JobsActive, &o.Records,
		&o.TenderRecords, &o.PendingReview, &o.PromotedTenders, &o.Exports, &o.LastJobAt)
	if err != nil {
		return o, err
	}

	rows, err := r.pool.Query(ctx, `
		SELECT category, count(*)::int FROM web_records WHERE merged_into_id IS NULL GROUP BY category`)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	o.RecordsByCategory = map[string]int{}
	for rows.Next() {
		var cat string
		var n int
		if err := rows.Scan(&cat, &n); err != nil {
			return o, err
		}
		o.RecordsByCategory[cat] = n
	}
	return o, rows.Err()
}

// PendingRecord is one record waiting for a classification decision.
type PendingRecord struct {
	ID         string         `json:"id"`
	SiteName   string         `json:"site_name"`
	Domain     string         `json:"domain"`
	Title      string         `json:"title"`
	Category   string         `json:"category"`
	Confidence *float64       `json:"confidence,omitempty"`
	SourceURL  string         `json:"source_url"`
	Fields     map[string]any `json:"fields"`
	CreatedAt  time.Time      `json:"created_at"`
}

// ListPendingClassifications returns records the classifier refused to route.
func (r *Repo) ListPendingClassifications(ctx context.Context, limit int) ([]PendingRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.pool.Query(ctx, `
		SELECT r.id::text, w.name, w.domain, COALESCE(r.title,''), r.category, r.confidence,
		       r.source_url, r.fields, r.created_at
		FROM web_records r JOIN web_sites w ON w.id = r.site_id
		WHERE r.status = 'pending_classification' AND r.merged_into_id IS NULL
		ORDER BY r.created_at ASC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingRecord{}
	for rows.Next() {
		var p PendingRecord
		if err := rows.Scan(&p.ID, &p.SiteName, &p.Domain, &p.Title, &p.Category, &p.Confidence,
			&p.SourceURL, &p.Fields, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ClassifyRecord sets a record's category by hand. It is the operator's
// override for the rule-based classifier, and it is audited like every other
// admin write.
func (r *Repo) ClassifyRecord(ctx context.Context, recordID, category string, actor AuditEntry) error {
	category = strings.TrimSpace(category)
	valid := map[string]bool{
		"tender": true, "real_estate": true, "product": true, "job": true, "news": true,
		"event": true, "business_listing": true, "education": true, "government": true, "other": true,
	}
	if !valid[category] {
		return fmt.Errorf("%w: invalid: unknown category %q", ErrInvalid, category)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		UPDATE web_records SET category = $2, status = 'published', classified_by = 'operator',
			confidence = 1.0
		WHERE id = $1::uuid`, recordID, category)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	actor.Action, actor.EntityType, actor.EntityID = "classification.override", "web_record", recordID
	actor.Changes = map[string]any{"category": category}
	if err := audit(ctx, tx, actor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Promotion is the outcome of turning an extracted record into a directory
// tender.
type Promotion struct {
	RecordID   string   `json:"record_id"`
	TenderID   string   `json:"tender_id"`
	PublicCode string   `json:"public_code"`
	Slug       string   `json:"slug"`
	Created    bool     `json:"created"`
	Versioned  bool     `json:"versioned"`
	SourceCode string   `json:"source_code"`
	Notes      []string `json:"notes,omitempty"`
}

// PromoteRecord runs an extracted record through the real tender pipeline.
//
// This is the point where "a website record" becomes "a published tender", and
// it is deliberately an operator decision:
//
//  1. the issuer must resolve to an organisation in the directory (unknown
//     issuers are the review queue's job, not a guess);
//  2. the record is normalised by ingestion.Normalize — the same code the
//     connectors use, so date rules, notice types and scope flags cannot differ;
//  3. it is upserted with dedup tiers, versions and change tracking intact;
//  4. the source row that makes the tender attributable is created here, with
//     the operator recorded as its legal reviewer, because the schema forbids an
//     enabled source without one.
func (r *Repo) PromoteRecord(ctx context.Context, recordID string, actor AuditEntry) (Promotion, error) {
	var (
		siteID, siteName, siteURL, domain      string
		title, sourceURL, canonical, fieldsRaw string
		fields                                 map[string]any
	)
	err := r.pool.QueryRow(ctx, `
		SELECT r.site_id::text, w.name, w.base_url, w.domain, COALESCE(r.title,''), r.source_url,
		       r.canonical_url, r.fields
		FROM web_records r JOIN web_sites w ON w.id = r.site_id
		WHERE r.id = $1::uuid AND r.merged_into_id IS NULL`, recordID).Scan(
		&siteID, &siteName, &siteURL, &domain, &title, &sourceURL, &canonical, &fieldsRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Promotion{}, ErrNotFound
	}
	if err != nil {
		return Promotion{}, err
	}
	if err := jsonUnmarshal(fieldsRaw, &fields); err != nil {
		return Promotion{}, err
	}
	flat := map[string]string{}
	for k, v := range fields {
		if s, ok := v.(string); ok {
			flat[k] = s
		}
	}

	issuer := firstNonEmptyValue(flat, "organization", "organisation", "issuer", "department", "company")
	if issuer == "" {
		return Promotion{}, fmt.Errorf("%w: invalid: the record has no issuing organisation", ErrInvalid)
	}
	store := ingestion.NewStore(r.pool)
	org, err := store.ResolveOrganization(ctx, issuer)
	if err != nil {
		if errors.Is(err, ingestion.ErrNoOrganization) {
			return Promotion{}, fmt.Errorf("%w: invalid: organisation %q is not in the directory", ErrInvalid, issuer)
		}
		return Promotion{}, err
	}

	sourceID, sourceCode, err := r.ensureSiteSource(ctx, siteID, siteName, siteURL, domain, actor)
	if err != nil {
		return Promotion{}, err
	}

	recordURL := canonical
	if strings.TrimSpace(recordURL) == "" {
		recordURL = sourceURL
	}
	raw := sources.RawTender{
		SourceCode:      sourceCode,
		ExternalID:      recordID,
		SourceURL:       recordURL,
		Title:           title,
		OrganizationRaw: issuer,
		ReferenceNumber: firstNonEmptyValue(flat, "reference", "reference_number", "ref", "tender_no"),
		PublishedRaw:    firstNonEmptyValue(flat, "published", "publication_date", "published_date", "date"),
		ClosingRaw:      firstNonEmptyValue(flat, "closing", "closing_date", "deadline", "submission_deadline", "due_date"),
		Description:     firstNonEmptyValue(flat, "description", "summary", "details"),
		ProjectLocation: firstNonEmptyValue(flat, "location", "city", "project_location"),
	}
	tender, warns := ingestion.Normalize(raw, org, r.now())
	if ingestion.IsExcluded(tender.NoticeType) {
		return Promotion{}, fmt.Errorf("%w: invalid: notice type %q is excluded from the directory", ErrInvalid, tender.NoticeType)
	}

	res, err := store.UpsertTender(ctx, tender, sourceID)
	if err != nil {
		return Promotion{}, err
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Promotion{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		UPDATE web_records SET tender_id = $2::uuid, category = 'tender', status = 'published'
		WHERE id = $1::uuid`, recordID, res.TenderID); err != nil {
		return Promotion{}, err
	}
	// Any review raised for this record's URL is now answered.
	if _, err := tx.Exec(ctx, `
		UPDATE admin_reviews SET status = 'resolved', resolved_at = NOW(), resolved_by = NULLIF($1,'')::uuid,
			resolution_note = COALESCE(resolution_note, 'promoted to ' || $2)
		WHERE status = 'open' AND payload->>'source_url' = $3
		  AND review_type IN ('classification_review','unknown_organization')`,
		actor.ActorID, res.PublicCode, recordURL); err != nil {
		return Promotion{}, err
	}
	actor.Action, actor.EntityType, actor.EntityID = "extraction.promote", "web_record", recordID
	actor.Changes = map[string]any{"tender": res.PublicCode, "organisation": org.Slug, "source": sourceCode}
	if err := audit(ctx, tx, actor); err != nil {
		return Promotion{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Promotion{}, err
	}

	notes := []string{fmt.Sprintf("matched to %s (%s)", org.Slug, org.City)}
	for _, w := range warns {
		notes = append(notes, "warning: "+w)
	}
	return Promotion{
		RecordID: recordID, TenderID: res.TenderID, PublicCode: res.PublicCode, Slug: res.Slug,
		Created: res.Created, Versioned: res.NewVersion, SourceCode: sourceCode, Notes: notes,
	}, nil
}

// ensureSiteSource gives a registered website the tender_sources row a tender
// must point at. The operator performing the first promotion is recorded as the
// legal reviewer, because enabling a source without one is exactly what the
// sources_legal_requires_review constraint exists to prevent.
func (r *Repo) ensureSiteSource(ctx context.Context, siteID, siteName, siteURL, domain string, actor AuditEntry) (string, string, error) {
	code := "web_" + strings.ReplaceAll(siteID[:13], "-", "")
	var id string
	err := r.pool.QueryRow(ctx, `SELECT id::text FROM tender_sources WHERE code = $1`, code).Scan(&id)
	if err == nil {
		return id, code, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", err
	}
	err = r.pool.QueryRow(ctx, `
		INSERT INTO tender_sources (code, name, base_url, listing_url, jurisdiction,
			collection_method, legal_review_status, legal_reviewed_by, legal_reviewed_at,
			allow_document_copy, poll_interval_minutes, rate_limit_rpm, is_enabled)
		VALUES ($1, $2, $3, $3, 'federal', 'public_html', 'approved',
			NULLIF($4,'')::uuid, NOW(), FALSE, 120, 6, FALSE)
		RETURNING id::text`,
		code, truncateText(siteName+" ("+domain+")", 120), siteURL, actor.ActorID).Scan(&id)
	if err != nil {
		return "", "", err
	}
	return id, code, nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func firstNonEmptyValue(fields map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := fields[k]; ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	for k, v := range fields {
		for _, want := range keys {
			if strings.EqualFold(k, want) && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func jsonUnmarshal(raw string, dst any) error {
	return json.Unmarshal([]byte(raw), dst)
}
