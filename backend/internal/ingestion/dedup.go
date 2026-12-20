package ingestion

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// MatchTier records which dedup rule fired, so QA can audit every merge
// (spec §5.4 requires a match_reason on each source record).
type MatchTier int

const (
	NoMatch MatchTier = iota
	TierSourceExternalID
	TierNormalizedReference
	TierTitleAndDeadline
	TierTitleOnly
)

func (t MatchTier) String() string {
	switch t {
	case TierSourceExternalID:
		return "tier1_source_external_id"
	case TierNormalizedReference:
		return "tier2_normalized_reference"
	case TierTitleAndDeadline:
		return "tier3_title_and_deadline"
	case TierTitleOnly:
		return "tier4_title_only_review"
	default:
		// The record created the tender rather than matching one.
		return "initial"
	}
}

// Confidence is stored in tender_source_records.match_confidence.
func (t MatchTier) Confidence() float64 {
	switch t {
	case TierSourceExternalID:
		return 1.00
	case TierNormalizedReference:
		return 0.98
	case TierTitleAndDeadline:
		return 0.90
	case TierTitleOnly:
		// Never auto-merged: this band goes to the review queue instead.
		return 0.75
	default:
		return 1.0 // a brand-new tender is by definition 100% itself
	}
}

// Thresholds are exported so tests and the admin review queue agree on them.
// They implement the spec §5.4 weight table: >= 0.90 auto-merges, 0.65–0.81
// is a human decision, and below 0.65 the records are simply different.
const (
	AutoMergeThreshold = 0.90
	ReviewFloor        = 0.65
	// CandidateWindow bounds how far back we look for a possible duplicate.
	CandidateWindow = 45 * 24 * time.Hour
	// DeadlineTolerance is how far apart two closing dates may be and still be
	// considered "the same deadline, re-quoted".
	DeadlineTolerance = 72 * time.Hour
)

// Match is the outcome of the dedup step.
type Match struct {
	TenderID string
	Tier     MatchTier
	TitleSim float64
	// ReviewCandidate is set when the evidence was too weak to merge but too
	// strong to ignore: the record is stored as its own tender and a
	// duplicate_candidate review is queued for a human.
	ReviewCandidate string
}

// FindMatch implements the tiered dedup from spec §5.4. It runs inside the
// caller's transaction so the read and the subsequent write are consistent.
func FindMatch(ctx context.Context, tx pgx.Tx, t *Tender, sourceID string) (Match, error) {
	// Tier 1 — the same record we already know, from the same source.
	var tenderID string
	err := tx.QueryRow(ctx, `
		SELECT tender_id FROM tender_source_records
		WHERE source_id = $1 AND external_id = $2`, sourceID, t.ExternalID).Scan(&tenderID)
	if err == nil {
		return Match{TenderID: tenderID, Tier: TierSourceExternalID, TitleSim: 1}, nil
	}
	if err != pgx.ErrNoRows {
		return Match{}, fmt.Errorf("dedup tier1: %w", err)
	}

	// Tier 2 — identical reference number issued by the same organisation,
	// possibly on a different portal.
	if t.NormalizedRef != "" {
		err = tx.QueryRow(ctx, `
			SELECT id FROM tenders
			WHERE organization_id = $1 AND normalized_reference = normalize_reference($2)
			ORDER BY created_at ASC LIMIT 1`, t.OrganizationID, t.NormalizedRef).Scan(&tenderID)
		if err == nil {
			return Match{TenderID: tenderID, Tier: TierNormalizedReference, TitleSim: 1}, nil
		}
		if err != pgx.ErrNoRows {
			return Match{}, fmt.Errorf("dedup tier2: %w", err)
		}
	}

	// Tiers 3 and 4 — fuzzy. Only same-org candidates from a bounded window can
	// match; anything else is a genuinely different tender.
	var since time.Time
	if t.PublicationDate != nil {
		since = t.PublicationDate.Add(-CandidateWindow)
	} else {
		since = time.Now().Add(-CandidateWindow)
	}
	rows, err := tx.Query(ctx, `
		SELECT id, title, publication_date, closing_date
		FROM tenders
		WHERE organization_id = $1
		  AND is_published
		  AND created_at >= $2
		ORDER BY created_at DESC
		LIMIT 200`, t.OrganizationID, since)
	if err != nil {
		return Match{}, fmt.Errorf("dedup candidates: %w", err)
	}
	defer rows.Close()

	var (
		bestID    string
		bestSim   float64
		bestTier  MatchTier
		reviewID  string
		reviewSim float64
	)
	for rows.Next() {
		var (
			id, title  string
			pub, close *time.Time
		)
		if err := rows.Scan(&id, &title, &pub, &close); err != nil {
			return Match{}, fmt.Errorf("dedup scan: %w", err)
		}
		sim := TitleSimilarity(t.Title, title)

		// Auto-merge needs both a near-identical title and a compatible
		// deadline; a high title score alone is only a review candidate.
		switch {
		case sim >= AutoMergeThreshold && deadlinesAgree(t.ClosingDate, close):
			if sim > bestSim {
				bestID, bestSim, bestTier = id, sim, TierTitleAndDeadline
			}
		case sim >= ReviewFloor:
			if sim > reviewSim {
				reviewID, reviewSim = id, sim
			}
		}
	}
	if err := rows.Err(); err != nil {
		return Match{}, err
	}
	if bestTier != NoMatch {
		return Match{TenderID: bestID, Tier: bestTier, TitleSim: bestSim}, nil
	}
	if reviewID != "" {
		return Match{Tier: NoMatch, ReviewCandidate: reviewID, TitleSim: reviewSim}, nil
	}
	return Match{Tier: NoMatch}, nil
}

// deadlinesAgree treats "both unknown" as agreement and "one unknown" as not
// enough evidence on its own.
// DeadlinesAgree exposes the matcher's deadline comparison so the accuracy tool
// can score the production rule rather than a copy of it.
func DeadlinesAgree(a, b *time.Time) bool { return deadlinesAgree(a, b) }

func deadlinesAgree(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	diff := a.Sub(*b)
	if diff < 0 {
		diff = -diff
	}
	return diff <= DeadlineTolerance
}
