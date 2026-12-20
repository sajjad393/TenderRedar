package ingestion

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

// ErrNoOrganization means the source published an issuer we have not onboarded
// yet. The record is quarantined rather than dropped so nothing is lost.
var ErrNoOrganization = errors.New("organization not recognised")

// Store persists normalised tenders. All writes for one tender happen in a
// single transaction: a tender without its source record, or a source record
// pointing at a missing tender, is worse than no write at all.
type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ResolveOrganization looks up the issuer by exact name, slug or alias, then
// falls back to trigram similarity plus a word-overlap test.
func (s *Store) ResolveOrganization(ctx context.Context, name string) (Organization, error) {
	if name == "" {
		return Organization{}, ErrNoOrganization
	}
	var org Organization
	// Exact name, slug, or registered alias. The alias branch is what makes a
	// portal that publishes "CDA" or a sub-office's own name resolve to the
	// parent organisation instead of creating a phantom one: RDA's accounts
	// office prints "RHQ Rawalpindi" on its notices, and that is the parent
	// authority, not a fourth Rawalpindi body.
	norm := NormalizeReference(name)
	err := s.pool.QueryRow(ctx, `
		SELECT o.id::text, o.slug, o.headquarters_city::text
		FROM organizations o
		WHERE o.is_active
		  AND (lower(o.name) = lower($1)
		       OR o.slug = lower($2)
		       OR lower(regexp_replace(o.name, '[^a-zA-Z0-9]+', '', 'g')) = lower($2)
		       OR EXISTS (SELECT 1 FROM organization_aliases a
		                  WHERE a.organization_id = o.id
		                    AND (lower(a.alias) = lower($1) OR a.normalized_alias = lower($2))))
		ORDER BY o.v1_approved DESC, o.created_at ASC
		LIMIT 1`, name, norm).Scan(&org.ID, &org.Slug, &org.City)
	if err == nil {
		return org, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Organization{}, err
	}

	// Fuzzy fallback. pg_trgm alone is not enough: a one-letter typo in a long
	// name scores ~0.85 while two genuinely different organisations can score
	// higher on a short name, so we combine trigram similarity with a
	// word-overlap test before accepting a match.
	rows, err := s.pool.Query(ctx, `
		SELECT o.id::text, o.slug, o.headquarters_city::text, o.name,
		       greatest(similarity(o.name, $1),
		                coalesce((SELECT max(similarity(a.alias, $1))
		                          FROM organization_aliases a
		                          WHERE a.organization_id = o.id), 0)) AS sim
		FROM organizations o
		WHERE o.is_active
		  AND (similarity(o.name, $1) > 0.70
		       OR EXISTS (SELECT 1 FROM organization_aliases a
		                  WHERE a.organization_id = o.id AND similarity(a.alias, $1) > 0.70))
		ORDER BY sim DESC
		LIMIT 10`, name)
	if err != nil {
		return Organization{}, err
	}
	defer rows.Close()

	type candidate struct {
		org  Organization
		name string
		sim  float64
		over float64
	}
	var best *candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.org.ID, &c.org.Slug, &c.org.City, &c.name, &c.sim); err != nil {
			return Organization{}, err
		}
		c.over = WordOverlap(c.name, name)
		if c.sim < 0.80 || c.over < 0.60 {
			continue
		}
		if best == nil || c.sim*c.over > best.sim*best.over {
			best = &c
		}
	}
	if err := rows.Err(); err != nil {
		return Organization{}, err
	}
	if best == nil {
		return Organization{}, fmt.Errorf("%w: %q", ErrNoOrganization, name)
	}
	return best.org, nil
}

// UpsertResult reports what the write actually did, for source_sync_logs.
type UpsertResult struct {
	TenderID   string
	PublicCode string
	Slug       string
	Created    bool
	NewVersion bool
	MatchTier  MatchTier
	TitleSim   float64
	// ReviewQueueID is set when the record was stored but a possible duplicate
	// was flagged for human review instead of being merged automatically.
	ReviewQueueID string
}

// UpsertTender runs the dedup tiers and then either inserts a new tender or
// refreshes the existing one (bumping tender_versions only when the content
// hash changed).
func (s *Store) UpsertTender(ctx context.Context, t *Tender, sourceID string) (UpsertResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return UpsertResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	m, err := FindMatch(ctx, tx, t, sourceID)
	if err != nil {
		return UpsertResult{}, err
	}

	res := UpsertResult{MatchTier: m.Tier, TitleSim: m.TitleSim}

	if m.TenderID == "" {
		code, id, slug, err := insertTender(ctx, tx, t, sourceID)
		if err != nil {
			return UpsertResult{}, err
		}
		res.TenderID, res.PublicCode, res.Slug, res.Created = id, code, slug, true
	} else {
		var bumped bool
		if err := refreshTender(ctx, tx, t, sourceID, m.TenderID, &bumped); err != nil {
			return UpsertResult{}, err
		}
		res.TenderID, res.NewVersion = m.TenderID, bumped
		if err := tx.QueryRow(ctx, `SELECT public_code, slug FROM tenders WHERE id = $1`, m.TenderID).
			Scan(&res.PublicCode, &res.Slug); err != nil {
			return UpsertResult{}, err
		}
	}

	if res.Created && m.ReviewCandidate != "" {
		// Weak evidence: store the record but ask a human before merging it.
		//
		// A source record can only have one *open* duplicate review
		// (uq_review_open_per_record), so re-processing the same record must
		// refresh that review instead of failing the whole upsert.
		//
		// Postgres cannot infer a partial unique index across a cast to a custom
		// enum in ON CONFLICT, so this is an explicit update-then-insert.
		reviewID, err := upsertDuplicateReview(ctx, tx, sourceID, res.TenderID, m.ReviewCandidate, t.ExternalID, t.Title, m.TitleSim)
		if err != nil {
			return UpsertResult{}, err
		}
		res.ReviewQueueID = reviewID
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO tender_source_records
			(tender_id, source_id, external_id, source_url, source_reference,
			 source_org_name, raw_payload, match_confidence, match_reason, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		ON CONFLICT (source_id, external_id) DO UPDATE
			SET source_url = EXCLUDED.source_url,
			    source_reference = EXCLUDED.source_reference,
			    raw_payload = EXCLUDED.raw_payload,
			    match_confidence = EXCLUDED.match_confidence,
			    match_reason = EXCLUDED.match_reason,
			    last_seen_at = now()`,
		res.TenderID, sourceID, t.ExternalID, t.SourceURL, nullIfEmpty(t.ReferenceNumber),
		nullIfEmpty(t.IssuingOffice), rawPayload(t), m.Tier.Confidence(), m.Tier.String()); err != nil {
		return UpsertResult{}, fmt.Errorf("source record: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return UpsertResult{}, err
	}
	return res, nil
}

func insertTender(ctx context.Context, tx pgx.Tx, t *Tender, sourceID string) (code, id, slug string, err error) {
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT nextval('tender_public_code_seq')`).Scan(&seq); err != nil {
		return "", "", "", err
	}
	code = fmt.Sprintf("TR-%06d", seq)
	slug = Slugify(t.Title, code)

	err = tx.QueryRow(ctx, `
		INSERT INTO tenders (
			public_code, slug, title, reference_number, normalized_reference,
			organization_id, organization_city, issuing_office, primary_source_id,
			procurement_type, notice_type, tender_nature, description, project_location,
			publication_date, publication_precision, closing_date, closing_precision,
			bid_opening_date, closing_timezone, estimated_value, bid_security_text,
			status, status_source, original_source_url, is_published, in_v1_scope,
			content_hash, last_verified_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7::hq_city, $8, $9,
			$10::procurement_type, $11::notice_type, $12, $13, $14,
			$15, $16::date_precision, $17, $18::date_precision,
			$19, 'Asia/Karachi', $20::numeric, $21,
			$22::tender_status, $23::status_evidence, $24, true, $25,
			$26, now()
		) RETURNING id::text`,
		code, slug, t.Title, nullIfEmpty(t.ReferenceNumber), nullIfEmpty(t.NormalizedRef),
		t.OrganizationID, t.OrganizationCity, nullIfEmpty(t.IssuingOffice), sourceID,
		t.ProcurementType, string(t.NoticeType), nullIfEmpty(t.TenderNature), nullIfEmpty(t.Description), nullIfEmpty(t.ProjectLocation),
		t.PublicationDate, string(t.PublicationPrecision), t.ClosingDate, string(t.ClosingPrecision),
		t.BidOpeningDate, t.EstimatedValue, nullIfEmpty(t.BidSecurityRaw),
		string(t.Status), string(t.StatusEvidence), t.SourceURL, t.InScope,
		t.ContentHash).Scan(&id)
	if err != nil {
		return "", "", "", err
	}

	// Version 1 is the tender as first published. Without it the first
	// amendment would have nothing to compare against.
	snapshot, err := snapshotJSON(t)
	if err != nil {
		return "", "", "", err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tender_versions (tender_id, version_no, snapshot, source_id)
		VALUES ($1, 1, $2, $3)
		ON CONFLICT (tender_id, version_no) DO NOTHING`,
		id, snapshot, sourceID); err != nil {
		return "", "", "", err
	}
	return code, id, slug, nil
}

func refreshTender(ctx context.Context, tx pgx.Tx, t *Tender, sourceID, tenderID string, bumped *bool) error {
	var currentHash string
	var currentVersion int
	if err := tx.QueryRow(ctx, `SELECT content_hash, current_version FROM tenders WHERE id = $1`, tenderID).
		Scan(&currentHash, &currentVersion); err != nil {
		return err
	}

	if currentHash == t.ContentHash {
		// Nothing changed: only the "still alive" evidence moves. The source URL
		// is refreshed too — it is an address, not content, and a portal moving
		// its detail pages must not create a phantom version.
		_, err := tx.Exec(ctx, `
			UPDATE tenders
			SET last_verified_at = now(), original_source_url = $2
			WHERE id = $1`, tenderID, t.SourceURL)
		return err
	}

	snapshot, err := snapshotJSON(t)
	if err != nil {
		return err
	}

	// What the listing now says, before the tenders row is overwritten: the
	// change log is built from this comparison and can never be reconstructed
	// afterwards.
	changes, err := changedFields(ctx, tx, tenderID, t)
	if err != nil {
		return err
	}

	// Every version keeps its own snapshot, the current one included. Storing
	// only the version being replaced would leave the newest amendment readable
	// from the tenders row alone, so the detail page could not show what the
	// previous version said about the very fields that just changed.
	if _, err := tx.Exec(ctx, `
		INSERT INTO tender_versions (tender_id, version_no, snapshot, source_id)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (tender_id, version_no) DO NOTHING`,
		tenderID, currentVersion+1, snapshot, sourceID); err != nil {
		return err
	}

	for _, c := range changes {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tender_changes (tender_id, version_no, field_name, old_value, new_value, source_id, source_url)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			tenderID, currentVersion+1, c.field, c.oldValue, c.newValue, sourceID, t.SourceURL); err != nil {
			return fmt.Errorf("record change to %s: %w", c.field, err)
		}
	}

	_, err = tx.Exec(ctx, `
		UPDATE tenders SET
			title = $2,
			reference_number = $3,
			normalized_reference = $4,
			issuing_office = $5,
			procurement_type = $6::procurement_type,
			notice_type = $7::notice_type,
			description = $8,
			project_location = $9,
			publication_date = $10,
			publication_precision = $11::date_precision,
			closing_date = $12,
			closing_precision = $13::date_precision,
			bid_opening_date = $14,
			estimated_value = $15::numeric,
			bid_security_text = $16,
			status = $17::tender_status,
			status_source = $18::status_evidence,
			in_v1_scope = $19,
			content_hash = $20,
			current_version = $21,
			last_verified_at = now(),
			updated_at = now()
		WHERE id = $1`,
		tenderID, t.Title, nullIfEmpty(t.ReferenceNumber), nullIfEmpty(t.NormalizedRef),
		nullIfEmpty(t.IssuingOffice), t.ProcurementType, string(t.NoticeType),
		nullIfEmpty(t.Description), nullIfEmpty(t.ProjectLocation),
		t.PublicationDate, string(t.PublicationPrecision),
		t.ClosingDate, string(t.ClosingPrecision), t.BidOpeningDate,
		t.EstimatedValue, nullIfEmpty(t.BidSecurityRaw),
		string(t.Status), string(t.StatusEvidence), t.InScope,
		t.ContentHash, currentVersion+1)
	if err != nil {
		return err
	}
	*bumped = true
	return nil
}

// snapshotJSON is the stored form of one version of a tender. It is what the
// change timeline diffs, so it must hold every field an amendment can alter.
func snapshotJSON(t *Tender) ([]byte, error) {
	return json.Marshal(map[string]any{
		"title":            t.Title,
		"reference_number": t.ReferenceNumber,
		"description":      t.Description,
		"notice_type":      string(t.NoticeType),
		"procurement_type": t.ProcurementType,
		"publication_date": t.PublicationDate,
		"closing_date":     t.ClosingDate,
		"bid_opening_date": t.BidOpeningDate,
		"estimated_value":  t.EstimatedValue,
		"status":           string(t.Status),
		"content_hash":     t.ContentHash,
	})
}

// changeRecord is one altered field, ready for tender_changes.
type changeRecord struct {
	field    string
	oldValue string
	newValue string
}

// changedFields diffs the stored tender against the freshly normalised one.
//
// Only fields a reader acts on are compared: an amendment to the closing date,
// the title, the reference or the description changes what a bidder does, while
// a re-worded whitespace or a refreshed source URL does not. Values are
// compared as text because that is what the change log stores and what the
// detail page shows.
func changedFields(ctx context.Context, tx pgx.Tx, tenderID string, t *Tender) ([]changeRecord, error) {
	var (
		oldTitle, oldRef, oldDesc, oldNotice, oldProc string
		oldPub, oldClosing, oldOpening, oldValue      string
		oldStatus                                     string
	)
	err := tx.QueryRow(ctx, `
		SELECT title,
		       COALESCE(reference_number, ''),
		       COALESCE(description, ''),
		       notice_type::text,
		       procurement_type::text,
		       COALESCE(to_char(publication_date AT TIME ZONE 'Asia/Karachi', 'YYYY-MM-DD'), ''),
		       COALESCE(to_char(closing_date AT TIME ZONE 'Asia/Karachi', 'YYYY-MM-DD'), ''),
		       COALESCE(to_char(bid_opening_date AT TIME ZONE 'Asia/Karachi', 'YYYY-MM-DD'), ''),
		       COALESCE(estimated_value::text, ''),
		       status::text
		FROM tenders WHERE id = $1`, tenderID).
		Scan(&oldTitle, &oldRef, &oldDesc, &oldNotice, &oldProc,
			&oldPub, &oldClosing, &oldOpening, &oldValue, &oldStatus)
	if err != nil {
		return nil, fmt.Errorf("read current values: %w", err)
	}

	// Dates are compared at day precision in Pakistan time: a portal that
	// republishes "15 Jan 2027" as "2027-01-15 00:00:00+05" has not amended
	// anything, and a bid deadline is a day, not an instant.
	day := func(tm *time.Time) string {
		if tm == nil {
			return ""
		}
		return tm.In(pktLoc()).Format("2006-01-02")
	}
	// Estimated value is a *string on the Tender (portals state it as text:
	// "Rs. 2.5 million"); compare the trimmed text so a portal re-wording it
	// still registers.
	money := func(v *string) string {
		if v == nil {
			return ""
		}
		return strings.TrimSpace(*v)
	}

	candidates := []changeRecord{
		{"title", strings.TrimSpace(oldTitle), strings.TrimSpace(t.Title)},
		{"reference_number", oldRef, strings.TrimSpace(t.ReferenceNumber)},
		{"description", oldDesc, strings.TrimSpace(t.Description)},
		{"notice_type", oldNotice, string(t.NoticeType)},
		{"procurement_type", oldProc, t.ProcurementType},
		{"publication_date", oldPub, day(t.PublicationDate)},
		{"closing_date", oldClosing, day(t.ClosingDate)},
		{"bid_opening_date", oldOpening, day(t.BidOpeningDate)},
		{"estimated_value", oldValue, money(t.EstimatedValue)},
		{"status", oldStatus, string(t.Status)},
	}

	out := make([]changeRecord, 0, len(candidates))
	for _, c := range candidates {
		if c.oldValue != c.newValue {
			out = append(out, c)
		}
	}
	return out, nil
}

// pktLoc is Pakistan Standard Time, the timezone every deadline on these
// portals is written in.
func pktLoc() *time.Location {
	if loc, err := time.LoadLocation("Asia/Karachi"); err == nil {
		return loc
	}
	return time.FixedZone("PKT", 5*60*60)
}

func rawPayload(t *Tender) []byte {
	b, err := json.Marshal(map[string]any{
		"source":      t.SourceCode,
		"external_id": t.ExternalID,
		"title":       t.Title,
		"reference":   t.ReferenceNumber,
		"notice_type": string(t.NoticeType),
		"closing_raw": fmtTime(t.ClosingDate),
		"fetched_at":  t.FetchedAt,
	})
	if err != nil {
		return []byte("{}")
	}
	return b
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// upsertDuplicateReview keeps exactly one open duplicate_candidate review per
// source record, updating it when the same record is seen again.
func upsertDuplicateReview(ctx context.Context, tx pgx.Tx, sourceID, tenderID, candidateID, externalID, title string, sim float64) (string, error) {
	payload, err := json.Marshal(map[string]any{
		"title":                title,
		"similarity":           sim,
		"auto_merge_threshold": AutoMergeThreshold,
	})
	if err != nil {
		return "", err
	}

	var id string
	err = tx.QueryRow(ctx, `
		UPDATE admin_reviews SET
			payload = $4,
			tender_id = $2,
			candidate_tender_id = $3
		WHERE review_type = 'duplicate_candidate'
		  AND source_id = $1
		  AND external_id = $5
		  AND status = 'open'
		RETURNING id::text`, sourceID, tenderID, candidateID, payload, externalID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("refresh duplicate review: %w", err)
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO admin_reviews
			(review_type, status, source_id, tender_id, candidate_tender_id, external_id, payload)
		VALUES ('duplicate_candidate', 'open', $1, $2, $3, $4, $5)
		RETURNING id::text`, sourceID, tenderID, candidateID, externalID, payload).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("queue duplicate review: %w", err)
	}
	return id, nil
}
