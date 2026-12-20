package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/ingestion"
)

// ExtractTenderRouter connects the universal extraction engine to the tender
// pipeline *without* letting a subscriber's website publish into the public
// directory on its own.
//
// Why a review rather than an automatic upsert: `tender_sources` carries a
// legal-review constraint, and "a user registered this site" is not a legal
// review. So a tender-shaped record from a registered site is stored in the
// owner's dataset and a classification_review is raised with everything an
// operator needs to promote it. Promotion (internal/admin) then runs the exact
// same Normalize + UpsertTender path the connectors use — the pipeline is
// reused, not bypassed, and the gate the schema already demands is respected.
type ExtractTenderRouter struct {
	Store *ingestion.Store
	Pool  *pgxpool.Pool
	Log   *slog.Logger
}

// NewExtractTenderRouter builds the router.
func NewExtractTenderRouter(store *ingestion.Store, pool *pgxpool.Pool, log *slog.Logger) *ExtractTenderRouter {
	return &ExtractTenderRouter{Store: store, Pool: pool, Log: log}
}

// RouteTender records the routing decision. A nil error with an empty tender id
// means "seen, stored, waiting for an operator" — not a failure.
func (r *ExtractTenderRouter) RouteTender(ctx context.Context, route extract.TenderRoute) (string, error) {
	name := strings.TrimSpace(route.Organization)
	payload := map[string]any{
		"site": route.SiteName, "source_url": route.SourceURL, "found_on": route.FoundOn,
		"title":            route.Title,
		"organization_raw": name, "reference": route.Reference,
		"published_raw": route.PublishedRaw, "closing_raw": route.ClosingRaw,
		"fields": route.Fields, "proposed": "tender",
	}

	if name == "" {
		r.raise(ctx, "unknown_organization", route, payload, "no issuing organisation was extracted")
		return "", nil
	}
	org, err := r.Store.ResolveOrganization(ctx, name)
	if err != nil {
		if r.Log != nil {
			r.Log.Info("extracted tender needs an organisation decision", "org", name, "url", route.SourceURL)
		}
		r.raise(ctx, "unknown_organization", route, payload, "organisation not in the directory")
		return "", nil
	}

	payload["organization_id"] = org.ID
	payload["organization_slug"] = org.Slug
	payload["hq_city"] = org.City
	r.raise(ctx, "classification_review", route, payload,
		fmt.Sprintf("tender-shaped record from %s, matched to %s — promote to the directory or reject", route.SiteName, org.Slug))
	return "", nil
}

// raise inserts one review row, de-duplicated on the source URL so a nightly run
// does not create the same review every hour.
func (r *ExtractTenderRouter) raise(ctx context.Context, kind string, route extract.TenderRoute, payload map[string]any, note string) {
	if r.Pool == nil {
		return
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, err = r.Pool.Exec(ctx, `
		INSERT INTO admin_reviews (review_type, status, external_id, payload)
		SELECT $1::review_type, 'open', $2, $3::jsonb
		WHERE NOT EXISTS (
			SELECT 1 FROM admin_reviews
			WHERE review_type = $1::review_type AND status = 'open' AND payload->>'source_url' = $2
		)`, kind, route.SourceURL, body)
	if err != nil && r.Log != nil {
		r.Log.Warn("could not raise extraction review", "err", err, "url", route.SourceURL, "note", note)
	}
}
