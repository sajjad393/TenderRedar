package admin

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/sources"
)

// ---------------------------------------------------------------------------
// Organisations
// ---------------------------------------------------------------------------

// OrgAdmin is an organisation as the directory admin sees it.
type OrgAdmin struct {
	ID            string   `json:"id"`
	Slug          string   `json:"slug"`
	Name          string   `json:"name"`
	Type          string   `json:"organization_type"`
	HQCity        string   `json:"headquarters_city"`
	V1Approved    bool     `json:"v1_approved"`
	Verification  string   `json:"verification_status"`
	IsActive      bool     `json:"is_active"`
	TenderCount   int      `json:"tender_count"`
	Aliases       []string `json:"aliases"`
	OfficialSite  *string  `json:"official_website,omitempty"`
	ProcurementAt *string  `json:"procurement_url,omitempty"`
}

func (r *Repo) ListOrganizations(ctx context.Context) ([]OrgAdmin, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT o.id::text, o.slug, o.name, o.organization_type, o.headquarters_city::text,
		       o.v1_approved, o.verification_status::text, o.is_active,
		       (SELECT count(*)::int FROM tenders t
		         WHERE t.organization_id = o.id AND t.merged_into_id IS NULL),
		       COALESCE((SELECT array_agg(a.alias ORDER BY a.alias)
		                 FROM organization_aliases a WHERE a.organization_id = o.id), '{}'),
		       o.official_website, o.procurement_url
		FROM organizations o
		ORDER BY o.name`)
	if err != nil {
		return nil, fmt.Errorf("list organizations: %w", err)
	}
	defer rows.Close()
	out := []OrgAdmin{}
	for rows.Next() {
		var o OrgAdmin
		if err := rows.Scan(&o.ID, &o.Slug, &o.Name, &o.Type, &o.HQCity, &o.V1Approved,
			&o.Verification, &o.IsActive, &o.TenderCount, &o.Aliases,
			&o.OfficialSite, &o.ProcurementAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// OrgPatch is the editable surface of an organisation.
type OrgPatch struct {
	V1Approved         *bool   `json:"v1_approved"`
	VerificationStatus *string `json:"verification_status"`
	IsActive           *bool   `json:"is_active"`
	OfficialWebsite    *string `json:"official_website"`
	ProcurementURL     *string `json:"procurement_url"`
	Note               string  `json:"note"`
}

var validVerification = map[string]bool{
	"pending": true, "verified": true, "rejected": true, "needs_review": true,
}

func (r *Repo) PatchOrganization(ctx context.Context, slug string, p OrgPatch, actor AuditEntry) (OrgAdmin, error) {
	if p.VerificationStatus != nil && !validVerification[*p.VerificationStatus] {
		return OrgAdmin{}, fmt.Errorf("%w: verification_status %q", ErrInvalid, *p.VerificationStatus)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return OrgAdmin{}, err
	}
	defer tx.Rollback(ctx)

	var id string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM organizations WHERE slug = $1 FOR UPDATE`,
		slug).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return OrgAdmin{}, ErrNotFound
		}
		return OrgAdmin{}, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE organizations SET
			v1_approved = COALESCE($2, v1_approved),
			verification_status = COALESCE($3::org_verification_status, verification_status),
			is_active = COALESCE($4, is_active),
			official_website = COALESCE($5, official_website),
			procurement_url = COALESCE($6, procurement_url),
			verified_at = CASE WHEN $3 = 'verified' THEN now() ELSE verified_at END,
			updated_at = now()
		WHERE id = $1`, id, p.V1Approved, p.VerificationStatus, p.IsActive,
		p.OfficialWebsite, p.ProcurementURL); err != nil {
		return OrgAdmin{}, fmt.Errorf("patch organization: %w", err)
	}

	actor.Action = "organization.update"
	actor.EntityType = "organization"
	actor.EntityID = id
	actor.Changes = map[string]any{
		"v1_approved": p.V1Approved, "verification_status": p.VerificationStatus,
		"is_active": p.IsActive, "note": p.Note,
	}
	if err := audit(ctx, tx, actor); err != nil {
		return OrgAdmin{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return OrgAdmin{}, err
	}

	all, err := r.ListOrganizations(ctx)
	if err != nil {
		return OrgAdmin{}, err
	}
	for _, o := range all {
		if o.Slug == slug {
			return o, nil
		}
	}
	return OrgAdmin{}, ErrNotFound
}

// AddAlias teaches the resolver another name for an organisation. This is the
// repair action for the `unknown_organization` review: add the alias, then let
// the next sync match it.
func (r *Repo) AddAlias(ctx context.Context, slug, alias string, actor AuditEntry) (OrgAdmin, error) {
	alias = strings.TrimSpace(alias)
	if len(alias) < 3 {
		return OrgAdmin{}, fmt.Errorf("%w: alias must be at least 3 characters", ErrInvalid)
	}
	if len(alias) > 200 {
		return OrgAdmin{}, fmt.Errorf("%w: alias is too long", ErrInvalid)
	}
	// The same normalisation the ingester uses, so an alias we add here actually
	// matches what the resolver computes (Go and SQL must agree byte-for-byte).
	normalized := ingestion.NormalizeReference(alias)
	if normalized == "" {
		return OrgAdmin{}, fmt.Errorf("%w: alias has no letters or digits", ErrInvalid)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return OrgAdmin{}, err
	}
	defer tx.Rollback(ctx)

	var id string
	if err := tx.QueryRow(ctx, `SELECT id::text FROM organizations WHERE slug = $1`,
		slug).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return OrgAdmin{}, ErrNotFound
		}
		return OrgAdmin{}, err
	}

	var taken string
	err = tx.QueryRow(ctx, `
		SELECT organization_id::text FROM organization_aliases WHERE normalized_alias = $1`,
		normalized).Scan(&taken)
	switch {
	case err == nil && taken != id:
		return OrgAdmin{}, fmt.Errorf("%w: that alias already belongs to another organisation", ErrConflict)
	case err == nil && taken == id:
		// Idempotent: re-adding an alias is a no-op, not an error.
	case errors.Is(err, pgx.ErrNoRows):
		if _, err := tx.Exec(ctx, `
			INSERT INTO organization_aliases (organization_id, alias, normalized_alias, source_hint)
			VALUES ($1, $2, $3, 'admin')`, id, alias, normalized); err != nil {
			return OrgAdmin{}, fmt.Errorf("insert alias: %w", err)
		}
	default:
		return OrgAdmin{}, err
	}

	actor.Action = "organization.alias_add"
	actor.EntityType = "organization"
	actor.EntityID = id
	actor.Changes = map[string]any{"alias": alias, "normalized": normalized}
	if err := audit(ctx, tx, actor); err != nil {
		return OrgAdmin{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return OrgAdmin{}, err
	}

	all, err := r.ListOrganizations(ctx)
	if err != nil {
		return OrgAdmin{}, err
	}
	for _, o := range all {
		if o.Slug == slug {
			return o, nil
		}
	}
	return OrgAdmin{}, ErrNotFound
}

// RemoveAlias deletes one alias (the resolver falls back to fuzzy matching).
func (r *Repo) RemoveAlias(ctx context.Context, slug, alias string, actor AuditEntry) (OrgAdmin, error) {
	normalized := ingestion.NormalizeReference(alias)
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return OrgAdmin{}, err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		DELETE FROM organization_aliases a
		USING organizations o
		WHERE a.organization_id = o.id AND o.slug = $1 AND a.normalized_alias = $2`,
		slug, normalized)
	if err != nil {
		return OrgAdmin{}, fmt.Errorf("delete alias: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return OrgAdmin{}, ErrNotFound
	}

	actor.Action = "organization.alias_remove"
	actor.EntityType = "organization"
	actor.EntityID = slug
	actor.Changes = map[string]any{"alias": alias, "normalized": normalized}
	if err := audit(ctx, tx, actor); err != nil {
		return OrgAdmin{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return OrgAdmin{}, err
	}

	all, err := r.ListOrganizations(ctx)
	if err != nil {
		return OrgAdmin{}, err
	}
	for _, o := range all {
		if o.Slug == slug {
			return o, nil
		}
	}
	return OrgAdmin{}, ErrNotFound
}

// ---------------------------------------------------------------------------
// CSV / JSON import
// ---------------------------------------------------------------------------

// ImportRow is one validated input row.
type ImportRow struct {
	Row        int      `json:"row"`
	ExternalID string   `json:"external_id,omitempty"`
	Title      string   `json:"title,omitempty"`
	Action     string   `json:"action,omitempty"` // created | updated | unchanged
	PublicCode string   `json:"public_code,omitempty"`
	Errors     []string `json:"errors,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// ImportReport is the validation report the operator sees. Rows that fail
// validation are reported and skipped — never silently dropped.
type ImportReport struct {
	RunID      string      `json:"run_id"`
	Total      int         `json:"rows_total"`
	Created    int         `json:"rows_created"`
	Updated    int         `json:"rows_updated"`
	Unchanged  int         `json:"rows_unchanged"`
	Rejected   int         `json:"rows_rejected"`
	Rows       []ImportRow `json:"rows"`
	DurationMs int64       `json:"duration_ms"`
}

// importColumns are the accepted headers. Anything else is a typo worth
// reporting rather than ignoring: a misspelled "closing_date" header would
// otherwise produce a batch of tenders with no deadlines.
var importColumns = map[string]bool{
	"title": true, "organization": true, "organization_slug": true,
	"external_id": true, "reference": true, "reference_number": true,
	"source_url": true, "url": true, "published": true, "publication_date": true,
	"closing": true, "closing_date": true, "notice_type": true, "category": true,
	"description": true, "city": true, "project_location": true,
	"bid_security": true, "estimated_cost": true, "contact": true,
}

const maxImportRows = 5000

// Import accepts CSV or JSON, validates every row, and upserts the good ones
// through the same normaliser the connectors use — an imported tender must be
// indistinguishable from a scraped one.
func (r *Repo) Import(ctx context.Context, body []byte, filename, formatKind string, actor AuditEntry) (ImportReport, error) {
	started := time.Now()
	report := ImportReport{Rows: []ImportRow{}}

	rawRows, err := parseImport(body, formatKind)
	if err != nil {
		return report, err
	}
	if len(rawRows) == 0 {
		return report, fmt.Errorf("%w: no rows found", ErrInvalid)
	}
	if len(rawRows) > maxImportRows {
		return report, fmt.Errorf("%w: %d rows exceeds the %d-row limit", ErrInvalid, len(rawRows), maxImportRows)
	}
	report.Total = len(rawRows)

	sourceID, sourceCode, err := r.manualSource(ctx)
	if err != nil {
		return report, err
	}

	for i, row := range rawRows {
		out := ImportRow{Row: i + 1}
		raw, rowErrs, warns := rowToTender(row, sourceCode)
		out.ExternalID = raw.ExternalID
		out.Title = raw.Title
		out.Warnings = warns
		if len(rowErrs) > 0 {
			out.Errors = rowErrs
			report.Rejected++
			report.Rows = append(report.Rows, out)
			continue
		}

		org, err := r.resolveOrgForImport(ctx, row)
		if err != nil {
			out.Errors = append(out.Errors, err.Error())
			report.Rejected++
			report.Rows = append(report.Rows, out)
			continue
		}

		tender, warns2 := ingestion.Normalize(raw, org, r.now())
		out.Warnings = append(out.Warnings, warningsFrom(warns2)...)
		if tender.Title == "" {
			out.Errors = append(out.Errors, "title is required")
			report.Rejected++
			report.Rows = append(report.Rows, out)
			continue
		}

		res, err := ingestion.NewStore(r.pool).UpsertTender(ctx, tender, sourceID)
		if err != nil {
			out.Errors = append(out.Errors, "could not store: "+err.Error())
			report.Rejected++
			report.Rows = append(report.Rows, out)
			continue
		}
		out.PublicCode = res.PublicCode
		switch {
		case res.Created:
			out.Action = "created"
			report.Created++
		case res.NewVersion:
			out.Action = "updated"
			report.Updated++
		default:
			out.Action = "unchanged"
			report.Unchanged++
		}
		report.Rows = append(report.Rows, out)
	}

	report.DurationMs = time.Since(started).Milliseconds()

	// Persist the run so the next operator can see what happened last time.
	reportJSON, _ := json.Marshal(report.Rows)
	if err := r.pool.QueryRow(ctx, `
		INSERT INTO import_runs
			(filename, format, rows_total, rows_created, rows_updated, rows_rejected, report, imported_by)
		VALUES (NULLIF($1, ''), $2, $3, $4, $5, $6, $7, $8)
		RETURNING id::text`,
		filename, formatKind, report.Total, report.Created, report.Updated, report.Rejected,
		reportJSON, nullIfEmpty(actor.ActorID)).Scan(&report.RunID); err != nil {
		return report, fmt.Errorf("record import run: %w", err)
	}

	actor.Action = "import.run"
	actor.EntityType = "import_run"
	actor.EntityID = report.RunID
	actor.Changes = map[string]any{
		"filename": filename, "format": formatKind, "total": report.Total,
		"created": report.Created, "updated": report.Updated,
		"rejected": report.Rejected, "unchanged": report.Unchanged,
	}
	if err := r.auditStandalone(ctx, actor); err != nil {
		return report, err
	}
	return report, nil
}

func (r *Repo) auditStandalone(ctx context.Context, e AuditEntry) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := audit(ctx, tx, e); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// manualSource returns the source that owns imported records.
func (r *Repo) manualSource(ctx context.Context) (id, code string, err error) {
	err = r.pool.QueryRow(ctx, `
		SELECT id::text, code FROM tender_sources
		WHERE collection_method = 'manual_import' ORDER BY code LIMIT 1`).Scan(&id, &code)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("%w: no manual_import source configured", ErrConflict)
	}
	return id, code, err
}

func (r *Repo) resolveOrgForImport(ctx context.Context, row map[string]string) (ingestion.Organization, error) {
	name := strings.TrimSpace(first(row, "organization", "organization_slug"))
	if name == "" {
		return ingestion.Organization{}, errors.New("organization is required")
	}
	// An explicit slug must exist; a free-text name goes through the same
	// resolver the connectors use, so imports cannot invent organisations.
	if slug := strings.TrimSpace(row["organization_slug"]); slug != "" {
		var org ingestion.Organization
		var name string
		err := r.pool.QueryRow(ctx, `
			SELECT id::text, name, slug, headquarters_city::text
			FROM organizations WHERE slug = $1`, slug).Scan(&org.ID, &name, &org.Slug, &org.City)
		if errors.Is(err, pgx.ErrNoRows) {
			return ingestion.Organization{}, fmt.Errorf("organization_slug %q does not exist", slug)
		}
		return org, err
	}
	org, err := ingestion.NewStore(r.pool).ResolveOrganization(ctx, name)
	if errors.Is(err, ingestion.ErrNoOrganization) {
		return ingestion.Organization{}, fmt.Errorf("organization %q is not in the directory", name)
	}
	return org, err
}

// rowToTender converts a validated row into the connector's raw shape.
func rowToTender(row map[string]string, sourceCode string) (sources.RawTender, []string, []string) {
	var errs, warns []string
	raw := sources.RawTender{
		SourceCode:      sourceCode,
		OrganizationRaw: strings.TrimSpace(first(row, "organization", "organization_slug")),
		Title:           strings.TrimSpace(row["title"]),
		ExternalID:      strings.TrimSpace(first(row, "external_id", "reference", "reference_number")),
		ReferenceNumber: strings.TrimSpace(first(row, "reference", "reference_number")),
		SourceURL:       strings.TrimSpace(first(row, "source_url", "url")),
		PublishedRaw:    strings.TrimSpace(first(row, "published", "publication_date")),
		ClosingRaw:      strings.TrimSpace(first(row, "closing", "closing_date")),
		NoticeTypeRaw:   strings.TrimSpace(row["notice_type"]),
		Description:     strings.TrimSpace(row["description"]),
		CategoryRaw:     strings.TrimSpace(row["category"]),

		ProjectLocation: strings.TrimSpace(row["project_location"]),
		BidSecurityRaw:  strings.TrimSpace(row["bid_security"]),
		Extra:           map[string]string{},
		FetchedAt:       time.Now(),
	}

	if raw.Title == "" {
		errs = append(errs, "title is required")
	} else if len(raw.Title) > 500 {
		errs = append(errs, "title is longer than 500 characters")
	}
	if raw.OrganizationRaw == "" {
		errs = append(errs, "organization is required")
	}
	if raw.SourceURL == "" {
		errs = append(errs, "source_url is required (it is the citation a reader clicks)")
	} else if !strings.HasPrefix(raw.SourceURL, "http://") && !strings.HasPrefix(raw.SourceURL, "https://") {
		errs = append(errs, "source_url must start with http:// or https://")
	}
	if raw.ExternalID == "" {
		// Without an external id the importer cannot dedupe against a re-import,
		// so derive one from the URL rather than silently creating duplicates.
		raw.ExternalID = "import-" + ingestion.NormalizeReference(raw.SourceURL)
		if len(raw.ExternalID) > 120 {
			raw.ExternalID = raw.ExternalID[:120]
		}
		warns = append(warns, "external_id missing; derived from source_url")
	}
	return raw, errs, warns
}

func warningsFrom(w ingestion.Warnings) []string {
	out := make([]string, 0, len(w))
	for _, item := range w {
		out = append(out, string(item))
	}
	return out
}

func first(row map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := row[k]; ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// parseImport turns the request body into normalised rows.
func parseImport(body []byte, format string) ([]map[string]string, error) {
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")) // Excel's BOM
	switch format {
	case "json":
		return parseJSONImport(body)
	case "csv", "":
		return parseCSVImport(body)
	default:
		return nil, fmt.Errorf("%w: format must be csv or json", ErrInvalid)
	}
}

func parseCSVImport(body []byte) ([]map[string]string, error) {
	rd := csv.NewReader(bytes.NewReader(body))
	rd.FieldsPerRecord = -1 // report ragged rows per row, not as a file error
	rd.TrimLeadingSpace = true

	header, err := rd.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: file is empty", ErrInvalid)
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	cols := make([]string, len(header))
	unknown := []string{}
	for i, h := range header {
		cols[i] = strings.ToLower(strings.TrimSpace(h))
		cols[i] = strings.ReplaceAll(cols[i], " ", "_")
		if cols[i] != "" && !importColumns[cols[i]] {
			unknown = append(unknown, header[i])
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("%w: unknown column(s): %s", ErrInvalid, strings.Join(unknown, ", "))
	}

	var out []map[string]string
	for {
		rec, err := rd.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A malformed line is reported as a rejected row by the caller when
			// possible; here we stop with a clear message naming the line.
			return out, fmt.Errorf("%w: line %d: %v", ErrInvalid, len(out)+2, err)
		}
		row := map[string]string{}
		for i, v := range rec {
			if i < len(cols) && cols[i] != "" {
				row[cols[i]] = strings.TrimSpace(v)
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func parseJSONImport(body []byte) ([]map[string]string, error) {
	var raw []map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		// Accept a single object too: one-row imports are common.
		var one map[string]any
		if err2 := json.Unmarshal(body, &one); err2 != nil {
			return nil, fmt.Errorf("%w: body is not a JSON array or object", ErrInvalid)
		}
		if nested, ok := one["tenders"]; ok {
			if arr, ok := nested.([]any); ok {
				return mapSlice(arr)
			}
		}
		raw = []map[string]any{one}
	}
	out := make([]map[string]string, 0, len(raw))
	for _, item := range raw {
		row := map[string]string{}
		for k, v := range item {
			key := strings.ToLower(strings.TrimSpace(k))
			if !importColumns[key] {
				continue // ignore unknown keys in JSON: they are often metadata
			}
			row[key] = stringify(v)
		}
		out = append(out, row)
	}
	return out, nil
}

func mapSlice(arr []any) ([]map[string]string, error) {
	out := make([]map[string]string, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: tenders[] must contain objects", ErrInvalid)
		}
		row := map[string]string{}
		for k, v := range m {
			key := strings.ToLower(strings.TrimSpace(k))
			if importColumns[key] {
				row[key] = stringify(v)
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func stringify(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case float64:
		// JSON numbers: keep integers integral so a year does not become 2026.0
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%v", t)
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}
