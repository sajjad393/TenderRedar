package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrInvalid marks a request that is well-formed but wrong; the API turns it
// into a 400 that names the field.
var ErrInvalid = errors.New("admin: invalid")

// ---------------------------------------------------------------------------
// Review queue
// ---------------------------------------------------------------------------

// Review is one queued item for a human.
type Review struct {
	ID             string         `json:"id"`
	ReviewType     string         `json:"review_type"`
	Status         string         `json:"status"`
	Priority       int            `json:"priority"`
	CreatedAt      time.Time      `json:"created_at"`
	SourceCode     *string        `json:"source_code,omitempty"`
	TenderID       *string        `json:"tender_id,omitempty"`
	TenderCode     *string        `json:"tender_public_code,omitempty"`
	TenderTitle    *string        `json:"tender_title,omitempty"`
	CandidateID    *string        `json:"candidate_tender_id,omitempty"`
	ExternalID     *string        `json:"external_id,omitempty"`
	Payload        map[string]any `json:"payload"`
	ResolutionNote *string        `json:"resolution_note,omitempty"`
	ResolvedAt     *time.Time     `json:"resolved_at,omitempty"`
}

// ReviewFilter narrows the queue. Empty fields mean "any".
type ReviewFilter struct {
	Status string
	Type   string
	Limit  int
}

func (r *Repo) ListReviews(ctx context.Context, f ReviewFilter) ([]Review, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 100
	}
	rows, err := r.pool.Query(ctx, `
		SELECT r.id::text, r.review_type::text, r.status::text, r.priority, r.created_at,
		       s.code, r.tender_id::text, t.public_code, t.title,
		       r.candidate_tender_id::text, r.external_id, r.payload,
		       r.resolution_note, r.resolved_at
		FROM admin_reviews r
		LEFT JOIN tender_sources s ON s.id = r.source_id
		LEFT JOIN tenders t ON t.id = r.tender_id
		WHERE ($1 = '' OR r.status = $1::review_status)
		  AND ($2 = '' OR r.review_type = $2::review_type)
		ORDER BY r.priority ASC, r.created_at ASC
		LIMIT $3`, f.Status, f.Type, f.Limit)
	if err != nil {
		return nil, fmt.Errorf("list reviews: %w", err)
	}
	defer rows.Close()
	out := []Review{}
	for rows.Next() {
		var rv Review
		var payload []byte
		if err := rows.Scan(&rv.ID, &rv.ReviewType, &rv.Status, &rv.Priority, &rv.CreatedAt,
			&rv.SourceCode, &rv.TenderID, &rv.TenderCode, &rv.TenderTitle,
			&rv.CandidateID, &rv.ExternalID, &payload, &rv.ResolutionNote, &rv.ResolvedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(payload, &rv.Payload)
		if rv.Payload == nil {
			rv.Payload = map[string]any{}
		}
		out = append(out, rv)
	}
	return out, rows.Err()
}

// Resolution is what the operator decided.
type Resolution struct {
	Action string `json:"action"` // approve | reject | resolve | ignore
	Note   string `json:"note"`
	// ClosingDate is required to approve a missing_closing_date review: the
	// operator types the date they read on the notice.
	ClosingDate string `json:"closing_date,omitempty"`
	// OrganizationID is required to approve an unknown_organization review.
	OrganizationID string `json:"organization_id,omitempty"`
	// KeepSeparate approves a duplicate_candidate as "these are different".
	Payload map[string]any `json:"payload,omitempty"`
}

var validActions = map[string]bool{"approve": true, "reject": true, "resolve": true, "ignore": true}

// resolvedStatus maps an operator action onto the stored status.
func resolvedStatus(action string) string {
	switch action {
	case "approve":
		return "approved"
	case "reject":
		return "rejected"
	case "ignore":
		return "ignored"
	default:
		return "resolved"
	}
}

// ResolveReview records the decision and applies its consequence, in one
// transaction. A review that says "we do not know the closing date" is only
// useful if approving it actually sets the closing date.
func (r *Repo) ResolveReview(ctx context.Context, id string, res Resolution, actor AuditEntry) (Review, error) {
	if !validActions[res.Action] {
		return Review{}, fmt.Errorf("%w: action must be approve, reject, resolve or ignore", ErrInvalid)
	}
	if strings.TrimSpace(res.Note) == "" {
		// The note is the whole audit value of the queue; refuse to lose it.
		return Review{}, fmt.Errorf("%w: note is required", ErrInvalid)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Review{}, err
	}
	defer tx.Rollback(ctx)

	var (
		reviewType, status string
		tenderID           *string
		sourceID           *string
		candidateID        *string
	)
	if err := tx.QueryRow(ctx, `
		SELECT review_type::text, status::text, tender_id::text, source_id::text,
		       candidate_tender_id::text
		FROM admin_reviews WHERE id = $1 FOR UPDATE`, id).Scan(
		&reviewType, &status, &tenderID, &sourceID, &candidateID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Review{}, ErrNotFound
		}
		return Review{}, err
	}
	if status != "open" {
		return Review{}, fmt.Errorf("%w: review is already %s", ErrConflict, status)
	}

	effects := map[string]any{}

	switch reviewType {
	case "missing_closing_date":
		if res.Action == "approve" {
			at, parseErr := parseClosing(res.ClosingDate)
			if parseErr != nil {
				return Review{}, parseErr
			}
			if tenderID == nil {
				return Review{}, fmt.Errorf("%w: review has no tender", ErrInvalid)
			}
			if _, err := tx.Exec(ctx, `
				UPDATE tenders SET closing_date = $2,
				       closing_precision = 'exact',
				       status = CASE
				           WHEN closing_date IS NULL AND status = 'unknown' THEN
				               CASE WHEN $2 < now() THEN 'closed'::tender_status
				                    WHEN $2 <= now() + interval '72 hours' THEN 'closing_soon'::tender_status
				                    ELSE 'open'::tender_status END
				           ELSE status END,
				       status_source = 'manual_override',
				       updated_at = now()
				WHERE id = $1`, *tenderID, at); err != nil {
				return Review{}, fmt.Errorf("apply closing date: %w", err)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tender_changes (tender_id, version_no, field_name, old_value, new_value, source_url)
				SELECT t.id, t.current_version, 'closing_date', NULL, $2::text, 'admin://review'
				FROM tenders t WHERE t.id = $1`, *tenderID, at.UTC().Format(time.RFC3339)); err != nil {
				return Review{}, fmt.Errorf("record closing change: %w", err)
			}
			effects["closing_date"] = at
			effects["status_source"] = "manual_override"
		}

	case "unknown_organization":
		if res.Action == "approve" {
			if res.OrganizationID == "" {
				return Review{}, fmt.Errorf("%w: organization_id is required to approve", ErrInvalid)
			}
			if tenderID == nil {
				return Review{}, fmt.Errorf("%w: review has no tender", ErrInvalid)
			}
			var orgName string
			if err := tx.QueryRow(ctx,
				`SELECT name FROM organizations WHERE id = $1`, res.OrganizationID).Scan(&orgName); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return Review{}, fmt.Errorf("%w: organization_id %s does not exist", ErrInvalid, res.OrganizationID)
				}
				return Review{}, err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE tenders SET organization_id = $2, updated_at = now() WHERE id = $1`,
				*tenderID, res.OrganizationID); err != nil {
				return Review{}, fmt.Errorf("relink organisation: %w", err)
			}
			effects["organization_id"] = res.OrganizationID
			effects["organization_name"] = orgName
		}

	case "duplicate_candidate":
		if res.Action == "approve" && candidateID != nil && tenderID != nil {
			// Approving a duplicate means merging the candidate into this record.
			merged, err := r.mergeTx(ctx, tx, *candidateID, *tenderID, actor)
			if err != nil {
				return Review{}, err
			}
			effects["merged_tender_id"] = merged
		}

	case "conflicting_amendment":
		if res.Action == "approve" && tenderID != nil && res.ClosingDate != "" {
			at, parseErr := parseClosing(res.ClosingDate)
			if parseErr != nil {
				return Review{}, parseErr
			}
			if _, err := tx.Exec(ctx, `
				UPDATE tenders SET closing_date = $2, closing_precision = 'exact',
				       status_source = 'manual_override', updated_at = now()
				WHERE id = $1`, *tenderID, at); err != nil {
				return Review{}, fmt.Errorf("apply amended date: %w", err)
			}
			effects["closing_date"] = at
		}

	case "invalid_document_link":
		if res.Action == "approve" && sourceID != nil {
			// Nothing to repair automatically: the operator either re-links the
			// document by hand or the next sync finds it. Record the decision.
			effects["note"] = "link flagged invalid"
		}
	}

	payload, _ := json.Marshal(effects)
	if _, err := tx.Exec(ctx, `
		UPDATE admin_reviews SET
			status = $2::review_status,
			resolution_note = $3,
			resolved_by = $4,
			resolved_at = now(),
			payload = payload || jsonb_build_object('resolution', $5::jsonb)
		WHERE id = $1`, id, resolvedStatus(res.Action), res.Note,
		nullIfEmpty(actor.ActorID), payload); err != nil {
		return Review{}, fmt.Errorf("resolve review: %w", err)
	}

	actor.Action = "review." + res.Action
	actor.EntityType = "admin_review"
	actor.EntityID = id
	actor.Changes = map[string]any{
		"review_type": reviewType, "note": res.Note, "effects": effects,
	}
	if err := audit(ctx, tx, actor); err != nil {
		return Review{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Review{}, err
	}

	reviews, err := r.ListReviews(ctx, ReviewFilter{Status: resolvedStatus(res.Action), Limit: 200})
	if err != nil {
		return Review{}, err
	}
	for _, rv := range reviews {
		if rv.ID == id {
			return rv, nil
		}
	}
	return Review{ID: id, ReviewType: reviewType, Status: resolvedStatus(res.Action)}, nil
}

// parseClosing accepts a date with or without a time and interprets a bare
// date in PKT, because that is how notices are written.
func parseClosing(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, fmt.Errorf("%w: closing_date is required to approve this review", ErrInvalid)
	}
	pkt := time.FixedZone("PKT", 5*3600)
	// Accepted: RFC3339, HTML datetime-local (…T15:04), with or without seconds,
	// and a bare date. A notice states a date and a time; an operator typing it
	// should not have to match a format exactly.
	for _, layout := range []string{
		time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04",
		"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02",
	} {
		if at, err := time.ParseInLocation(layout, v, pkt); err == nil {
			return at, nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: closing_date %q is not a date (YYYY-MM-DD or RFC3339)", ErrInvalid, v)
}

// ---------------------------------------------------------------------------
// Merge
// ---------------------------------------------------------------------------

// MergeOutcome reports what happened to the loser's data.
type MergeOutcome struct {
	MergedTenderID string `json:"merged_tender_id"`
	SurvivorID     string `json:"survivor_id"`
	DocumentsMoved int    `json:"documents_moved"`
	ChangesMoved   int    `json:"changes_moved"`
	SourceLinks    int    `json:"source_links_moved"`
}

// Merge folds one tender into another. The survivor keeps its public code; the
// loser keeps its row (a public code may already be cited) but is unpublished
// and flagged, so `visible` hides it and the detail endpoint redirects.
func (r *Repo) Merge(ctx context.Context, loserCode, survivorCode string, actor AuditEntry) (MergeOutcome, error) {
	if strings.EqualFold(loserCode, survivorCode) {
		return MergeOutcome{}, fmt.Errorf("%w: cannot merge a tender into itself", ErrInvalid)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return MergeOutcome{}, err
	}
	defer tx.Rollback(ctx)

	loserID, err := tenderIDByCode(ctx, tx, loserCode)
	if err != nil {
		return MergeOutcome{}, err
	}
	survivorID, err := tenderIDByCode(ctx, tx, survivorCode)
	if err != nil {
		return MergeOutcome{}, err
	}

	out, err := r.mergeTx(ctx, tx, loserID, survivorID, actor)
	if err != nil {
		return MergeOutcome{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return MergeOutcome{}, err
	}
	return out, nil
}

func tenderIDByCode(ctx context.Context, tx pgx.Tx, codeOrSlug string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		SELECT id::text FROM tenders
		WHERE (public_code = $1 OR slug = $1 OR id::text = $1) AND merged_into_id IS NULL`,
		codeOrSlug).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: tender %q", ErrNotFound, codeOrSlug)
	}
	return id, err
}

// mergeTx is the shared body of "loser → survivor", used by both the explicit
// merge endpoint and by approving a duplicate_candidate review.
func (r *Repo) mergeTx(ctx context.Context, tx pgx.Tx, loserID, survivorID string, actor AuditEntry) (MergeOutcome, error) {
	var out MergeOutcome
	out.MergedTenderID, out.SurvivorID = loserID, survivorID

	// Move the evidence: documents, change history and source links belong to
	// the surviving record, otherwise the merged page loses its provenance.
	tag, err := tx.Exec(ctx, `UPDATE tender_documents SET tender_id = $2 WHERE tender_id = $1`, loserID, survivorID)
	if err != nil {
		return out, fmt.Errorf("move documents: %w", err)
	}
	out.DocumentsMoved = int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `UPDATE tender_changes SET tender_id = $2 WHERE tender_id = $1`, loserID, survivorID)
	if err != nil {
		return out, fmt.Errorf("move changes: %w", err)
	}
	out.ChangesMoved = int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `UPDATE tender_source_records SET tender_id = $2 WHERE tender_id = $1`, loserID, survivorID)
	if err != nil {
		return out, fmt.Errorf("move source links: %w", err)
	}
	out.SourceLinks = int(tag.RowsAffected())

	if _, err := tx.Exec(ctx, `
		UPDATE tenders SET
			merged_into_id = $2, merged_at = now(), is_published = false, updated_at = now()
		WHERE id = $1`, loserID, survivorID); err != nil {
		return out, fmt.Errorf("mark merged: %w", err)
	}
	// Anything queued against the loser is now pointless.
	if _, err := tx.Exec(ctx, `
		UPDATE admin_reviews SET status = 'resolved', resolved_at = now(),
		       resolution_note = COALESCE(resolution_note, 'superseded by merge')
		WHERE tender_id = $1 AND status = 'open'`, loserID); err != nil {
		return out, fmt.Errorf("close loser reviews: %w", err)
	}

	if actor.Action == "" {
		actor.Action = "tender.merge"
	}
	actor.EntityType = "tender"
	actor.EntityID = loserID
	if actor.Changes == nil {
		actor.Changes = map[string]any{}
	}
	actor.Changes["survivor_id"] = survivorID
	actor.Changes["documents_moved"] = out.DocumentsMoved
	actor.Changes["source_links_moved"] = out.SourceLinks
	if err := audit(ctx, tx, actor); err != nil {
		return out, err
	}
	return out, nil
}
