package catalog

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned for an unknown tender code/slug, organisation slug or
// category slug — the HTTP layer turns it into a 404, never a 500.
var ErrNotFound = errors.New("not found")

// ErrMerged is returned when a public code now points at another record. The
// code is preserved on merge precisely so that a link someone already cited
// keeps working: the API answers 301 to the survivor instead of 404.
type ErrMerged struct {
	SurvivorCode string
}

func (e ErrMerged) Error() string {
	return "tender merged into " + e.SurvivorCode
}

// Repo is the read-only catalog repository.
type Repo struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// visible is the single definition of "publicly listable". Every public query
// starts from it, so a future endpoint cannot accidentally leak auctions, jobs,
// out-of-scope organisations or unpublished drafts.
const visible = `
	t.is_published = TRUE
	AND t.in_v1_scope = TRUE
	AND t.notice_type NOT IN ('auction','job','other')`

// argBuilder accumulates positional parameters for pgx.
type argBuilder struct {
	args []any
}

func (b *argBuilder) add(v any) string {
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(len(b.args))
}

// where turns a Filter into SQL plus the bind arguments. The third return is a
// relevance expression, empty unless the caller searched for text.
func where(f Filter) (string, []any, string, error) {
	b := &argBuilder{}
	conds := []string{visible}
	rank := ""

	if q := strings.TrimSpace(f.Q); q != "" {
		// Three ways to match, because each covers what the others miss:
		//
		//   - the tsquery, once with the simple dictionary (exact tokens) and
		//     once with english (so "tanks" finds "Water Tank"), with a ":*"
		//     suffix so a half-typed word still matches;
		//   - ILIKE on title/code/reference, which survives punctuation the
		//     parser would drop ("P-25175/2026");
		//   - trigram similarity on the issuer name, for a typo the parser
		//     cannot fix ("watr").
		if tsq := tsqueryFor(q); tsq != "" {
			ps, pe := b.add(tsq), b.add(tsq)
			raw := b.add(q)
			qCond := fmt.Sprintf(`(
		t.search_vector @@ to_tsquery('simple', %[1]s)
		OR t.search_vector @@ to_tsquery('english', %[2]s)
		OR t.title ILIKE '%%' || %[3]s || '%%'
		OR t.public_code = upper(%[3]s)
		OR t.reference_number ILIKE '%%' || %[3]s || '%%'
		OR o.name %% %[3]s)`, ps, pe, raw)
			if flat := flatten(q); len(flat) >= 2 {
				pf := b.add(flat)
				qCond = fmt.Sprintf(`(%s
		OR regexp_replace(lower(t.title || ' ' || COALESCE(t.reference_number, '')), '[^a-z0-9]+', '', 'g')
		   LIKE '%%' || %s || '%%'
		OR regexp_replace(lower(o.name), '[^a-z0-9]+', '', 'g') LIKE '%%' || %s || '%%')`,
					qCond, pf, pf)
			}
			if f.Relaxed {
				// "watr" is not a word, but it is one transposition away from
				// one. Trigram similarity against the individual words — not
				// the whole title, which would drown a short query — is what
				// makes a typo forgiving without making the search sloppy.
				qCond = fmt.Sprintf(`(%[1]s OR
		EXISTS (SELECT 1 FROM unnest(tsvector_to_array(to_tsvector('simple', unaccent(t.title)))) w
		         WHERE similarity(w, %[2]s) >= 0.3)
		OR EXISTS (SELECT 1 FROM unnest(tsvector_to_array(to_tsvector('simple', unaccent(o.name)))) w
		         WHERE similarity(w, %[2]s) >= 0.3))`, qCond, raw)
			}
			conds = append(conds, qCond)
			rank = fmt.Sprintf(
				"GREATEST(ts_rank_cd(t.search_vector, to_tsquery('simple', %[1]s)), "+
					"ts_rank_cd(t.search_vector, to_tsquery('english', %[2]s)))"+
					" + CASE WHEN t.public_code = upper(%[3]s) OR t.reference_number = %[3]s"+
					" THEN 0.5 ELSE 0 END", ps, pe, raw)
		} else {
			// The query was all punctuation and whitespace: ILIKE only.
			raw := b.add(q)
			conds = append(conds, fmt.Sprintf(
				`(t.title ILIKE '%%' || %[1]s || '%%' OR o.name %% %[1]s)`, raw))
		}
	}
	if f.OrganizationID != "" {
		conds = append(conds, "t.organization_id = "+b.add(f.OrganizationID)+"::uuid")
	}
	if f.OrganizationSlug != "" {
		conds = append(conds, "o.slug = "+b.add(f.OrganizationSlug))
	}
	if f.HQCity != "" {
		// Filter and display must read the same column, otherwise a filter can
		// show rows whose badge says something else.
		conds = append(conds, "o.headquarters_city = "+b.add(f.HQCity)+"::hq_city")
	}
	if f.ProjectLocation != "" {
		conds = append(conds, "t.project_location ILIKE '%' || "+b.add(f.ProjectLocation)+" || '%'")
	}
	if f.CategorySlug != "" {
		conds = append(conds, "c.slug = "+b.add(f.CategorySlug))
	}
	if f.NoticeType != "" {
		conds = append(conds, "t.notice_type = "+b.add(f.NoticeType)+"::notice_type")
	}
	if f.Status != "" {
		conds = append(conds, "t.status = "+b.add(f.Status)+"::tender_status")
	}
	if f.SourceCode != "" {
		conds = append(conds, "EXISTS (SELECT 1 FROM tender_source_records r JOIN tender_sources s ON s.id = r.source_id WHERE r.tender_id = t.id AND s.code = "+b.add(f.SourceCode)+")")
	}
	if f.PublishedFrom != nil {
		conds = append(conds, "t.publication_date >= "+b.add(*f.PublishedFrom))
	}
	if f.PublishedTo != nil {
		conds = append(conds, "t.publication_date < "+b.add(*f.PublishedTo))
	}
	if f.ClosingFrom != nil {
		conds = append(conds, "t.closing_date >= "+b.add(*f.ClosingFrom))
	}
	if f.ClosingTo != nil {
		conds = append(conds, "t.closing_date < "+b.add(*f.ClosingTo))
	}
	return strings.Join(conds, "\n\tAND "), b.args, rank, nil
}

const cardColumns = `
	t.id::text, t.public_code, t.slug, t.title, t.reference_number,
	o.id::text, o.slug, o.name, o.headquarters_city::text,
	t.issuing_office, t.notice_type::text, t.procurement_type::text,
	c.slug, c.name, t.project_location,
	t.publication_date, t.closing_date, t.closing_precision::text,
	t.status::text, t.status_source::text,
	t.estimated_value::text, t.currency,
	t.original_source_url, t.last_verified_at`

func scanCard(row pgx.Row, extra ...any) (TenderCard, error) {
	var c TenderCard
	dest := []any{
		&c.ID, &c.PublicCode, &c.Slug, &c.Title, &c.ReferenceNumber,
		&c.Organization.ID, &c.Organization.Slug, &c.Organization.Name, &c.Organization.HQCity,
		&c.IssuingOffice, &c.NoticeType, &c.ProcurementType,
		&c.Category, &c.Category, &c.ProjectLocation,
		&c.PublicationDate, &c.ClosingDate, &c.ClosingPrecision,
		&c.Status, &c.StatusSource,
		&c.EstimatedValue, &c.Currency,
		&c.SourceURL, &c.LastVerifiedAt,
	}
	// Category is two nullable columns; scan into a holder so a NULL category
	// does not wipe the whole row.
	var catSlug, catName *string
	dest[12], dest[13] = &catSlug, &catName
	dest = append(dest, extra...)
	if err := row.Scan(dest...); err != nil {
		return c, err
	}
	if catSlug != nil {
		c.Category = &CategoryRef{Slug: *catSlug, Name: derefString(catName, *catSlug)}
	}
	return c, nil
}

func derefString(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}

// tsqueryFor turns a person's search box into a tsquery: every word becomes a
// prefix term joined with AND, so "water tan" already matches "Water Tank" and
// a trailing partial word is not a dead end. It returns "" when nothing
// usable is left, because an empty tsquery would match nothing at all.
func tsqueryFor(q string) string {
	var terms []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 2 {
			terms = append(terms, cur.String()+":*")
		}
		cur.Reset()
	}
	for _, r := range strings.ToLower(q) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur.WriteRune(r)
		default:
			// Punctuation separates words ("P-25175/2026" searches both parts);
			// everything else in a tsquery is operator syntax we never accept
			// from a user.
			flush()
		}
	}
	flush()
	if len(terms) == 0 {
		return ""
	}
	if len(terms) > 8 {
		terms = terms[:8] // a wall of words is not a query, it is an attack
	}
	return strings.Join(terms, " & ")
}

// flatten removes everything that is not a letter or digit, the same way the
// expression indexes in 0007 do, so "sector g10" meets "Sector G-10" and
// "CDA/PROC/2026/9002" meets "cdaproc20269002".
func flatten(q string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(q) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ListTenders returns one page plus facet counts.
//
// A search that matches nothing is retried once with typo tolerance, because
// "watr tank" finding zero results is a worse answer than "did you mean". The
// second pass only ever runs on an empty page 1 of a text search, so the extra
// scan cannot be provoked repeatedly by paging.
func (r *Repo) ListTenders(ctx context.Context, f Filter) (Page, error) {
	// Normalise the page here as well as in listTenders: the retry below must
	// not be skipped just because the caller left Page at its zero value.
	firstPage := f.Page < 1
	page, err := r.listTenders(ctx, f)
	if err != nil {
		return page, err
	}
	if len(page.Items) == 0 && strings.TrimSpace(f.Q) != "" && !f.Relaxed && firstPage {
		relaxed := f
		relaxed.Relaxed = true
		if near, nearErr := r.listTenders(ctx, relaxed); nearErr == nil && len(near.Items) > 0 {
			near.Relaxed = true
			return near, nil
		}
	}
	return page, err
}

func (r *Repo) listTenders(ctx context.Context, f Filter) (Page, error) {
	if f.Limit <= 0 || f.Limit > 50 {
		f.Limit = 20
	}
	if f.Page < 1 {
		f.Page = 1
	}
	if f.Sort == "" {
		f.Sort = SortNewest
	}

	whereSQL, args, rankExpr, err := where(f)
	if err != nil {
		return Page{}, err
	}

	var orderSQL string
	// Snapshot the WHERE arguments before adding pagination parameters: the
	// facet query binds only the former, and Postgres rejects surplus params.
	b := &argBuilder{args: append([]any(nil), args...)}
	switch f.Sort {
	case SortClosingSoon:
		// "Closing soon" means the deadline has not passed: ordering by a
		// deadline that already expired would surface the archive, not the
		// opportunities.
		whereSQL += "\n\tAND t.closing_date IS NOT NULL AND t.closing_date >= now()"
		orderSQL = "t.closing_date ASC, t.id ASC"
		if f.Cursor != nil {
			cp := b.add(f.Cursor.ClosingDate)
			idp := b.add(f.Cursor.ID)
			whereSQL += fmt.Sprintf("\n\tAND (t.closing_date, t.id) > (%s, %s::uuid)", cp, idp)
		}
	case SortRelevance:
		// Only meaningful with a query; without one it degrades to newest.
		if rankExpr != "" {
			orderSQL = rankExpr + " DESC, t.publication_date DESC NULLS LAST, t.id DESC"
		} else {
			orderSQL = "t.publication_date DESC NULLS LAST, t.created_at DESC, t.id DESC"
		}
	default:
		if rankExpr != "" {
			// Searching without asking for an order means "best match first".
			orderSQL = rankExpr + " DESC, t.publication_date DESC NULLS LAST, t.id DESC"
		} else {
			orderSQL = "t.publication_date DESC NULLS LAST, t.created_at DESC, t.id DESC"
		}
	}
	whereArgs := append([]any(nil), b.args...)

	lb := &argBuilder{args: append([]any(nil), whereArgs...)}
	var limitSQL string
	if f.Sort == SortClosingSoon {
		limitSQL = " LIMIT " + lb.add(f.Limit+1)
	} else {
		offset := (f.Page - 1) * f.Limit
		limitSQL = " LIMIT " + lb.add(f.Limit+1) + " OFFSET " + lb.add(offset)
	}

	listSQL := fmt.Sprintf(`
		SELECT %s
		FROM tenders t
		JOIN organizations o ON o.id = t.organization_id
		LEFT JOIN tender_categories c ON c.id = t.category_id
		WHERE %s
		ORDER BY %s%s`, cardColumns, whereSQL, orderSQL, limitSQL)

	rows, err := r.pool.Query(ctx, listSQL, lb.args...)
	if err != nil {
		return Page{}, fmt.Errorf("list tenders: %w", err)
	}
	defer rows.Close()

	page := Page{Items: []TenderCard{}, Page: f.Page, Limit: f.Limit}
	for rows.Next() {
		card, err := scanCard(rows)
		if err != nil {
			return Page{}, fmt.Errorf("scan tender: %w", err)
		}
		page.Items = append(page.Items, card)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	if len(page.Items) > f.Limit {
		page.HasMore = true
		page.Items = page.Items[:f.Limit]
	}
	if f.Sort == SortClosingSoon && page.HasMore && len(page.Items) > 0 {
		last := page.Items[len(page.Items)-1]
		if last.ClosingDate != nil {
			page.NextCursor = &Cursor{ClosingDate: *last.ClosingDate, ID: last.ID}
		}
	}

	facets, err := r.facets(ctx, whereSQL, whereArgs)
	if err != nil {
		return Page{}, err
	}
	page.Facets = facets
	return page, nil
}

// facets computes the sidebar counts over the same filtered set, ignoring
// pagination. One round trip, four grouped scans over the same predicate.
func (r *Repo) facets(ctx context.Context, whereSQL string, args []any) (Facets, error) {
	sql := fmt.Sprintf(`
		WITH f AS (
			SELECT t.id, t.status::text AS status, t.organization_city::text AS city,
			       COALESCE(c.slug, 'uncategorised') AS category, t.notice_type::text AS notice_type
			FROM tenders t
			JOIN organizations o ON o.id = t.organization_id
			LEFT JOIN tender_categories c ON c.id = t.category_id
			WHERE %s
		)
		SELECT 'status', status, count(*) FROM f GROUP BY status
		UNION ALL
		SELECT 'city', city, count(*) FROM f GROUP BY city
		UNION ALL
		SELECT 'category', category, count(*) FROM f GROUP BY category
		UNION ALL
		SELECT 'notice', notice_type, count(*) FROM f GROUP BY notice_type`, whereSQL)

	rows, err := r.pool.Query(ctx, sql, args...)
	if err != nil {
		return Facets{}, fmt.Errorf("facets: %w", err)
	}
	defer rows.Close()

	out := Facets{
		ByStatus:   map[string]int{},
		ByCity:     map[string]int{},
		ByCategory: map[string]int{},
		ByNotice:   map[string]int{},
	}
	seenTotal := false
	for rows.Next() {
		var dim, key string
		var count int
		if err := rows.Scan(&dim, &key, &count); err != nil {
			return Facets{}, err
		}
		switch dim {
		case "status":
			out.ByStatus[key] = count
			if !seenTotal {
				out.Total = count
				seenTotal = false // total is computed below from the status split
			}
		case "city":
			out.ByCity[key] = count
		case "category":
			out.ByCategory[key] = count
		case "notice":
			out.ByNotice[key] = count
		}
	}
	if err := rows.Err(); err != nil {
		return Facets{}, err
	}
	// The status dimension partitions the set, so its sum is the true total.
	out.Total = 0
	for _, n := range out.ByStatus {
		out.Total += n
	}
	return out, nil
}

// GetTender resolves a public code, slug or UUID.
func (r *Repo) GetTender(ctx context.Context, codeOrSlug string) (*TenderDetail, error) {
	q := `
		SELECT ` + cardColumns + `,
			t.description, t.bid_opening_date, t.bid_security_text, t.tender_nature,
			t.procurement_method, t.closing_timezone, t.current_version,
			pt.id::text, pt.public_code, pt.slug, pt.title, pt.notice_type::text
		FROM tenders t
		JOIN organizations o ON o.id = t.organization_id
		LEFT JOIN tender_categories c ON c.id = t.category_id
		LEFT JOIN tenders pt ON pt.id = t.parent_tender_id
		WHERE ` + visible + `
		  AND (t.public_code = $1 OR t.slug = $1 OR t.id::text = $1)`

	var (
		desc, bidSecurity, nature, method                         *string
		opening                                                   *time.Time
		closingTZ                                                 string
		version                                                   int
		parentID, parentCode, parentSlug, parentTitle, parentType *string
		err                                                       error
	)
	row := r.pool.QueryRow(ctx, q, codeOrSlug)
	var card TenderCard
	card, err = scanCard(row,
		&desc, &opening, &bidSecurity, &nature,
		&method, &closingTZ, &version,
		&parentID, &parentCode, &parentSlug, &parentTitle, &parentType)
	if errors.Is(err, pgx.ErrNoRows) {
		// It may have been merged rather than never having existed. A merged
		// tender is invisible to `visible`, so ask explicitly.
		var survivor string
		mergeErr := r.pool.QueryRow(ctx, `
			SELECT s.public_code
			FROM tenders t JOIN tenders s ON s.id = t.merged_into_id
			WHERE (t.public_code = $1 OR t.slug = $1 OR t.id::text = $1)
			  AND t.merged_into_id IS NOT NULL
			LIMIT 1`, codeOrSlug).Scan(&survivor)
		if mergeErr == nil {
			return nil, ErrMerged{SurvivorCode: survivor}
		}
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get tender: %w", err)
	}

	card.BidOpeningDate = opening
	detail := &TenderDetail{
		TenderCard:        card,
		Description:       desc,
		BidSecurityText:   bidSecurity,
		TenderNature:      nature,
		ProcurementMethod: method,
		ClosingTimezone:   closingTZ,
		Version:           version,
		Sources:           []SourceRecord{},
		Documents:         []Document{},
		Changes:           []Change{},
	}
	if parentID != nil {
		detail.Parent = &ParentRef{
			ID: *parentID, PublicCode: derefString(parentCode, ""),
			Slug: derefString(parentSlug, ""), Title: derefString(parentTitle, ""),
			NoticeType: derefString(parentType, ""),
		}
	}

	if detail.Sources, err = r.sourcesFor(ctx, detail.ID); err != nil {
		return nil, err
	}
	if detail.Documents, err = r.documentsFor(ctx, detail.ID); err != nil {
		return nil, err
	}
	if detail.Changes, err = r.changesFor(ctx, detail.ID); err != nil {
		return nil, err
	}
	return detail, nil
}

func (r *Repo) sourcesFor(ctx context.Context, tenderID string) ([]SourceRecord, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT s.code, s.name, r.external_id, r.source_url, r.source_reference,
		       r.match_confidence::float8, r.match_reason, r.last_seen_at
		FROM tender_source_records r
		JOIN tender_sources s ON s.id = r.source_id
		WHERE r.tender_id = $1
		ORDER BY r.match_confidence DESC, s.code`, tenderID)
	if err != nil {
		return nil, fmt.Errorf("sources: %w", err)
	}
	defer rows.Close()
	out := []SourceRecord{}
	for rows.Next() {
		var s SourceRecord
		if err := rows.Scan(&s.SourceCode, &s.SourceName, &s.ExternalID, &s.URL,
			&s.Reference, &s.Confidence, &s.MatchReason, &s.LastSeenAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *Repo) documentsFor(ctx context.Context, tenderID string) ([]Document, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT d.id::text, d.doc_type, d.title, d.original_url, d.mime_type, d.file_size_bytes,
		       d.scan_status::text, d.ocr_status::text, d.fetch_status::text,
		       d.storage_key, d.version_no
		FROM tender_documents d
		WHERE d.tender_id = $1 AND d.is_latest
		ORDER BY d.doc_type, d.created_at`, tenderID)
	if err != nil {
		return nil, fmt.Errorf("documents: %w", err)
	}
	defer rows.Close()
	out := []Document{}
	for rows.Next() {
		var d Document
		if err := rows.Scan(&d.ID, &d.DocType, &d.Title, &d.URL, &d.MimeType, &d.FileSize,
			&d.ScanStatus, &d.OCRStatus, &d.FetchStatus, &d.StorageKey, &d.Version); err != nil {
			return nil, err
		}
		// Whether we host a copy is public information; the key itself is not.
		d.HasCopy = d.StorageKey != nil
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r *Repo) changesFor(ctx context.Context, tenderID string) ([]Change, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT field_name, old_value, new_value, detected_at, source_url
		FROM tender_changes
		WHERE tender_id = $1
		ORDER BY detected_at DESC, field_name
		LIMIT 50`, tenderID)
	if err != nil {
		return nil, fmt.Errorf("changes: %w", err)
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.FieldName, &c.OldValue, &c.NewValue, &c.DetectedAt, &c.SourceURL); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListOrganizations returns V1-approved organisations with live tender counts.
func (r *Repo) ListOrganizations(ctx context.Context, hqCity, orgType, q string, page, limit int) ([]OrganizationRow, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if page < 1 {
		page = 1
	}
	b := &argBuilder{}
	conds := []string{"o.is_active", "o.v1_approved"}
	if hqCity != "" {
		conds = append(conds, "o.headquarters_city = "+b.add(hqCity)+"::hq_city")
	}
	if orgType != "" {
		conds = append(conds, "o.organization_type = "+b.add(orgType))
	}
	if q != "" {
		p := b.add(q)
		conds = append(conds, "(o.name ILIKE '%'||"+p+"||'%' OR o.name % "+p+")")
	}
	whereSQL := strings.Join(conds, "\n\tAND ")

	var total int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM organizations o WHERE `+whereSQL, b.args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	args := append(append([]any{}, b.args...), limit, (page-1)*limit)
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		SELECT o.id::text, o.slug, o.name, o.organization_type, o.headquarters_city::text,
		       o.official_website, o.procurement_url,
		       (SELECT count(*) FROM tenders t
		        WHERE t.organization_id = o.id AND %s
		          AND t.status IN ('open','closing_soon','upcoming')) AS active
		FROM organizations o
		WHERE %s
		ORDER BY active DESC, o.name
		LIMIT $%d OFFSET $%d`, visible, whereSQL, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list organizations: %w", err)
	}
	defer rows.Close()

	out := []OrganizationRow{}
	for rows.Next() {
		var o OrganizationRow
		if err := rows.Scan(&o.ID, &o.Slug, &o.Name, &o.Type, &o.HQCity,
			&o.Website, &o.ProcurementURL, &o.ActiveTenders); err != nil {
			return nil, 0, err
		}
		out = append(out, o)
	}
	return out, total, rows.Err()
}

// GetOrganization returns one organisation with its alias list.
func (r *Repo) GetOrganization(ctx context.Context, slug string) (*OrganizationDetail, error) {
	var o OrganizationDetail
	err := r.pool.QueryRow(ctx, `
		SELECT o.id::text, o.slug, o.name, o.organization_type, o.headquarters_city::text,
		       o.official_website, o.procurement_url, o.headquarters_address,
		       (SELECT count(*) FROM tenders t
		        WHERE t.organization_id = o.id AND `+visible+`
		          AND t.status IN ('open','closing_soon','upcoming'))
		FROM organizations o
		WHERE o.slug = $1 AND o.is_active AND o.v1_approved`, slug).
		Scan(&o.ID, &o.Slug, &o.Name, &o.Type, &o.HQCity, &o.Website,
			&o.ProcurementURL, &o.Address, &o.ActiveTenders)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	rows, err := r.pool.Query(ctx, `
		SELECT alias FROM organization_aliases WHERE organization_id = $1 ORDER BY alias`, o.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	o.Aliases = []string{}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		o.Aliases = append(o.Aliases, a)
	}
	return &o, rows.Err()
}

// ListCategories returns the standard taxonomy with live counts.
func (r *Repo) ListCategories(ctx context.Context) ([]CategoryRow, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT c.id::text, c.slug, c.name, c.description,
		       (SELECT count(*) FROM tenders t
		        WHERE t.category_id = c.id AND `+visible+`
		          AND t.status IN ('open','closing_soon','upcoming'))
		FROM tender_categories c
		ORDER BY c.sort_order, c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CategoryRow{}
	for rows.Next() {
		var c CategoryRow
		if err := rows.Scan(&c.ID, &c.Slug, &c.Name, &c.Description, &c.ActiveTenders); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListSources is the transparency list: what we collect, from where, under what
// legal status, and when it was last verified.
func (r *Repo) ListSources(ctx context.Context) ([]SourceRow, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT s.code, s.name, s.base_url, s.jurisdiction::text, s.legal_review_status::text,
		       s.last_success_at, s.robots_checked_at,
		       (SELECT count(*) FROM tender_source_records rcd
		        JOIN tenders t ON t.id = rcd.tender_id
		        WHERE rcd.source_id = s.id AND `+visible+`) AS tender_count
		FROM tender_sources s
		WHERE s.is_enabled
		  AND s.legal_review_status IN ('approved','restricted_links_only')
		  -- The manual import channel is not a portal; it has nothing to show
		  -- the public on a coverage page.
		  AND s.collection_method <> 'manual_import'
		ORDER BY s.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SourceRow{}
	for rows.Next() {
		var s SourceRow
		if err := rows.Scan(&s.Code, &s.Name, &s.BaseURL, &s.Jurisdiction,
			&s.LegalReviewStatus, &s.LastSuccessAt, &s.LastVerifiedAt, &s.TenderCount); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Stats powers the home page KPIs without loading rows.
type Stats struct {
	Total      int `json:"total"`
	Open       int `json:"open"`
	Closing72h int `json:"closing_72h"`
	New24h     int `json:"new_24h"`
	Orgs       int `json:"organizations"`
	Sources    int `json:"sources"`
}

func (r *Repo) Stats(ctx context.Context, now time.Time) (Stats, error) {
	var s Stats
	err := r.pool.QueryRow(ctx, `
		SELECT
			count(*),
			count(*) FILTER (WHERE t.status IN ('open','closing_soon')),
			count(*) FILTER (WHERE t.closing_date IS NOT NULL
			                   AND t.closing_date > $1 AND t.closing_date <= $1 + interval '72 hours'),
			count(*) FILTER (WHERE t.first_seen_at >= $1 - interval '24 hours')
		FROM tenders t WHERE `+visible, now).
		Scan(&s.Total, &s.Open, &s.Closing72h, &s.New24h)
	if err != nil {
		return s, fmt.Errorf("stats: %w", err)
	}
	if err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM organizations WHERE is_active AND v1_approved`).Scan(&s.Orgs); err != nil {
		return s, err
	}
	if err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM tender_sources
		 WHERE is_enabled AND legal_review_status IN ('approved','restricted_links_only')`).Scan(&s.Sources); err != nil {
		return s, err
	}
	return s, nil
}
