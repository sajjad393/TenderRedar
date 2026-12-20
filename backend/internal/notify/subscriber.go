package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	// ErrTenderNotFound means the code or id does not name a public tender.
	ErrTenderNotFound = errors.New("tender not found")
	// ErrBadReference means a category/org id in the preference does not exist.
	ErrBadReference = errors.New("unknown category or organisation")
	// ErrBadToken is an unsubscribe token that does not verify.
	ErrBadToken = errors.New("invalid unsubscribe token")
	// ErrNoCriteria means the preference has nothing to match on.
	ErrNoCriteria = errors.New("no alert criteria set")
)

// SavedTender is one bookmark, shaped for the account page.
type SavedTender struct {
	TenderID        string     `json:"tender_id"`
	PublicCode      string     `json:"public_code"`
	Slug            string     `json:"slug"`
	Title           string     `json:"title"`
	Organization    string     `json:"organization"`
	HQCity          string     `json:"hq_city"`
	Location        string     `json:"project_location,omitempty"`
	Status          string     `json:"status"`
	ClosingDate     *time.Time `json:"closing_date,omitempty"`
	PublicationDate *time.Time `json:"publication_date,omitempty"`
	Note            *string    `json:"note,omitempty"`
	SavedAt         time.Time  `json:"saved_at"`
	DaysLeft        *int       `json:"days_left,omitempty"`
}

// PreferencesFor is the JSON shape of a preference, kept separate from the row
// because it exposes names for the ids the user picked.
type PreferencesFor struct {
	ID           string     `json:"id"`
	Keywords     []string   `json:"keywords"`
	CategoryIDs  []string   `json:"category_ids"`
	OrgIDs       []string   `json:"org_ids"`
	HQCities     []string   `json:"hq_cities"`
	Cadence      string     `json:"digest_cadence"`
	IsEnabled    bool       `json:"is_enabled"`
	QuietHours   bool       `json:"quiet_hours"`
	LastDigestAt *time.Time `json:"last_digest_at,omitempty"`
	// Names resolve the ids so the account page can render chips without a
	// second round trip. A stale id is reported, not silently dropped.
	CategoryNames map[string]string `json:"category_names,omitempty"`
	OrgNames      map[string]string `json:"org_names,omitempty"`
	HasCriteria   bool              `json:"has_criteria"`
}

// ListSaved returns the caller's bookmarks, soonest deadline first, then newest.
func (s *Service) ListSaved(ctx context.Context, userID string) ([]SavedTender, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT t.id::text, t.public_code, t.slug, t.title, o.name,
		       t.organization_city::text, coalesce(t.project_location, ''),
		       t.status::text, t.closing_date, t.publication_date,
		       st.note, st.created_at
		FROM saved_tenders st
		JOIN tenders t ON t.id = st.tender_id
		JOIN organizations o ON o.id = t.organization_id
		WHERE st.user_id = $1
		ORDER BY t.closing_date NULLS LAST, st.created_at DESC
		LIMIT 200`, userID)
	if err != nil {
		return nil, fmt.Errorf("list saved tenders: %w", err)
	}
	defer rows.Close()

	out := make([]SavedTender, 0, 8)
	now := s.Now()
	for rows.Next() {
		var it SavedTender
		if err := rows.Scan(&it.TenderID, &it.PublicCode, &it.Slug, &it.Title, &it.Organization,
			&it.HQCity, &it.Location, &it.Status, &it.ClosingDate, &it.PublicationDate,
			&it.Note, &it.SavedAt); err != nil {
			return nil, fmt.Errorf("scan saved tender: %w", err)
		}
		if it.ClosingDate != nil {
			d := int(it.ClosingDate.Sub(now).Hours() / 24)
			it.DaysLeft = &d
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// SaveTender bookmarks a tender by public code or uuid. The bool reports
// whether the row was new, so the API can answer 201 versus 200.
func (s *Service) SaveTender(ctx context.Context, userID, codeOrID string, note *string) (bool, error) {
	var tenderID string
	err := s.Pool.QueryRow(ctx, `
		SELECT id::text FROM tenders
		WHERE (public_code = $1 OR id::text = $1)
		  AND is_published = TRUE
		  AND merged_into_id IS NULL`, strings.TrimSpace(codeOrID)).Scan(&tenderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrTenderNotFound
	}
	if err != nil {
		return false, fmt.Errorf("lookup tender: %w", err)
	}

	// xmax = 0 is true only for a freshly inserted row: ON CONFLICT DO UPDATE
	// still reports one affected row, so RowsAffected cannot tell "saved" from
	// "was already saved".
	var inserted bool
	err = s.Pool.QueryRow(ctx, `
		INSERT INTO saved_tenders (user_id, tender_id, note)
		VALUES ($1, $2, NULLIF($3, ''))
		ON CONFLICT (user_id, tender_id) DO UPDATE
		SET note = COALESCE(NULLIF(EXCLUDED.note, ''), saved_tenders.note)
		RETURNING (xmax = 0)`,
		userID, tenderID, deref(note)).Scan(&inserted)
	if err != nil {
		return false, fmt.Errorf("save tender: %w", err)
	}
	return inserted, nil
}

// UnsaveTender removes a bookmark; the bool reports whether anything changed.
func (s *Service) UnsaveTender(ctx context.Context, userID, codeOrID string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `
		DELETE FROM saved_tenders st
		USING tenders t
		WHERE st.tender_id = t.id
		  AND st.user_id = $1
		  AND (t.public_code = $2 OR t.id::text = $2)`, userID, strings.TrimSpace(codeOrID))
	if err != nil {
		return false, fmt.Errorf("unsave tender: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// Preferences returns the caller's rule, creating a disabled-but-empty one on
// first visit so the account page always has something to edit.
func (s *Service) Preferences(ctx context.Context, userID string) (PreferencesFor, error) {
	if _, err := s.Pool.Exec(ctx, `
		INSERT INTO notification_preferences (user_id, channel, digest_cadence)
		VALUES ($1, 'email', 'daily')
		ON CONFLICT (user_id) DO NOTHING`, userID); err != nil {
		return PreferencesFor{}, fmt.Errorf("ensure preference: %w", err)
	}

	var out PreferencesFor
	err := s.Pool.QueryRow(ctx, `
		SELECT id::text, keywords, category_ids::text[], org_ids::text[],
		       hq_cities::text[], digest_cadence, is_enabled, quiet_hours, last_digest_at
		FROM notification_preferences WHERE user_id = $1`, userID).
		Scan(&out.ID, &out.Keywords, &out.CategoryIDs, &out.OrgIDs, &out.HQCities,
			&out.Cadence, &out.IsEnabled, &out.QuietHours, &out.LastDigestAt)
	if err != nil {
		return out, fmt.Errorf("load preference: %w", err)
	}
	out.HasCriteria = Preference{
		Keywords: out.Keywords, CategoryIDs: out.CategoryIDs,
		OrgIDs: out.OrgIDs, Cities: out.HQCities,
	}.HasCriteria()

	out.CategoryNames, err = s.names(ctx, "tender_categories", out.CategoryIDs)
	if err != nil {
		return out, err
	}
	out.OrgNames, err = s.names(ctx, "organizations", out.OrgIDs)
	return out, err
}

func (s *Service) names(ctx context.Context, table string, ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// table is one of two literals chosen by the caller, never user input.
	rows, err := s.Pool.Query(ctx, `SELECT id::text, name FROM `+table+` WHERE id = ANY ($1::uuid[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("resolve %s names: %w", table, err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// SavePreferences replaces the caller's rule.
//
// Ids are verified before they are stored: a preference pointing at a deleted
// category would silently match nothing forever, and the user would have no way
// to tell why their alerts went quiet.
func (s *Service) SavePreferences(ctx context.Context, userID string, p Preference) (PreferencesFor, error) {
	if err := s.verifyIDs(ctx, "tender_categories", p.CategoryIDs); err != nil {
		return PreferencesFor{}, err
	}
	if err := s.verifyIDs(ctx, "organizations", p.OrgIDs); err != nil {
		return PreferencesFor{}, err
	}
	if !p.Cadence.Valid() {
		p.Cadence = Daily
	}

	_, err := s.Pool.Exec(ctx, `
		INSERT INTO notification_preferences
			(user_id, channel, keywords, category_ids, org_ids, hq_cities,
			 digest_cadence, is_enabled, quiet_hours)
		VALUES ($1, 'email',
		        COALESCE($2::text[], '{}'::text[]),
		        COALESCE($3::uuid[], '{}'::uuid[]),
		        COALESCE($4::uuid[], '{}'::uuid[]),
		        COALESCE($5::hq_city[], '{}'::hq_city[]),
		        $6, $7, $8)
		ON CONFLICT (user_id) DO UPDATE SET
			keywords = EXCLUDED.keywords,
			category_ids = EXCLUDED.category_ids,
			org_ids = EXCLUDED.org_ids,
			hq_cities = EXCLUDED.hq_cities,
			digest_cadence = EXCLUDED.digest_cadence,
			is_enabled = EXCLUDED.is_enabled,
			quiet_hours = EXCLUDED.quiet_hours,
			updated_at = now()`,
		userID, nonEmpty(p.Keywords), p.CategoryIDs, p.OrgIDs, p.Cities,
		string(p.Cadence), p.IsEnabled, p.QuietHours)
	if err != nil {
		return PreferencesFor{}, fmt.Errorf("save preference: %w", err)
	}
	return s.Preferences(ctx, userID)
}

func (s *Service) verifyIDs(ctx context.Context, table string, ids []string) error {
	ids = nonEmpty(ids)
	if len(ids) == 0 {
		return nil
	}
	var found int
	if err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM `+table+` WHERE id = ANY ($1::uuid[])`, ids).Scan(&found); err != nil {
		return fmt.Errorf("verify %s: %w", table, err)
	}
	if found != len(ids) {
		return ErrBadReference
	}
	return nil
}

// SendTest renders and mails the caller's digest immediately.
//
// It uses the real matcher over the last 30 days, so the mail is a truthful
// preview: if it shows nothing, the alerts really are too narrow.
func (s *Service) SendTest(ctx context.Context, userID string) (int, error) {
	pref, err := s.Preferences(ctx, userID)
	if err != nil {
		return 0, err
	}
	if !pref.HasCriteria {
		return 0, ErrNoCriteria
	}
	row, err := s.loadPreference(ctx, pref.ID)
	if err != nil {
		return 0, err
	}
	if s.Sender == nil {
		return 0, errors.New("no mail transport configured")
	}
	suppressed, err := s.IsSuppressed(ctx, row.Email)
	if err != nil {
		return 0, err
	}
	if suppressed {
		return 0, ErrSuppressed
	}

	win := Window{Start: s.Now().AddDate(0, 0, -30), End: s.Now()}
	matches, err := s.Matches(ctx, row, win, s.MaxMatches)
	if err != nil {
		return 0, err
	}

	token, err := s.Token.Sign(row.ID)
	if err != nil {
		return 0, err
	}
	msg, err := Render(RenderInput{
		FullName: row.FullName, Email: row.Email, Matches: matches, Window: win,
		Unsubscribe: s.BaseURL + "/alerts/unsubscribe?token=" + token,
		BaseURL:     s.BaseURL, Now: s.Now(), Loc: s.Loc, Total: len(matches),
	})
	if err != nil {
		return 0, err
	}
	msg.Subject = "Test: " + msg.Subject
	if _, err := s.Sender.Send(ctx, msg); err != nil {
		return 0, err
	}
	return len(matches), nil
}

func (s *Service) loadPreference(ctx context.Context, prefID string) (Preference, error) {
	var p Preference
	err := s.Pool.QueryRow(ctx, `
		SELECT p.id::text, p.user_id::text, u.email, coalesce(u.full_name, ''),
		       p.channel, p.keywords, p.category_ids::text[], p.org_ids::text[],
		       p.hq_cities::text[], p.digest_cadence, p.is_enabled, p.quiet_hours,
		       coalesce(p.unsubscribe_token, ''), p.last_digest_at
		FROM notification_preferences p
		JOIN users u ON u.id = p.user_id
		WHERE p.id = $1`, prefID).
		Scan(&p.ID, &p.UserID, &p.Email, &p.FullName, &p.Channel, &p.Keywords,
			&p.CategoryIDs, &p.OrgIDs, &p.Cities, &p.Cadence, &p.IsEnabled,
			&p.QuietHours, &p.UnsubscribeToken, &p.LastDigestAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrBadToken
	}
	if err != nil {
		return p, fmt.Errorf("load preference: %w", err)
	}
	return p, nil
}

// PreferenceByToken resolves an unsubscribe token.
//
// Two forms are accepted. The signed one is what we mint: it carries an expiry,
// so a link forwarded or leaked eventually dies. The bare random column is kept
// working because links already sitting in someone's inbox must not break when
// the format changes. Both are looked up as tokens — never as ids, which is
// what made a 48-character hex string arrive at Postgres as a uuid and fail as
// "unavailable" instead of "invalid".
func (s *Service) PreferenceByToken(ctx context.Context, token string) (Preference, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return Preference{}, ErrBadToken
	}
	if s.Token != nil {
		if prefID, err := s.Token.Verify(token); err == nil {
			return s.loadPreference(ctx, prefID)
		}
	}
	return s.loadPreferenceByToken(ctx, token)
}

func (s *Service) loadPreferenceByToken(ctx context.Context, token string) (Preference, error) {
	var prefID string
	err := s.Pool.QueryRow(ctx, `
		SELECT id::text FROM notification_preferences WHERE unsubscribe_token = $1`,
		token).Scan(&prefID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Preference{}, ErrBadToken
	}
	if err != nil {
		return Preference{}, fmt.Errorf("look up unsubscribe token: %w", err)
	}
	return s.loadPreference(ctx, prefID)
}

// Unsubscribe disables the preference behind a token. It is idempotent: a
// double-click on the link in an email client must not be an error page.
func (s *Service) Unsubscribe(ctx context.Context, token string) (Preference, error) {
	pref, err := s.PreferenceByToken(ctx, token)
	if err != nil {
		return pref, ErrBadToken
	}
	if _, err := s.Pool.Exec(ctx, `
		UPDATE notification_preferences
		SET is_enabled = FALSE, updated_at = now()
		WHERE id = $1`, pref.ID); err != nil {
		return pref, fmt.Errorf("unsubscribe: %w", err)
	}
	pref.IsEnabled = false
	return pref, nil
}

// RecordEmailEvent stores a provider event and suppresses on bounce/complaint.
// The returned string is what happened, for the provider's log.
func (s *Service) RecordEmailEvent(ctx context.Context, email, event, providerID string, detail map[string]any) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	detailJSON := "{}"
	if raw, err := json.Marshal(detail); err == nil && len(detail) > 0 {
		detailJSON = string(raw)
	}
	tag, err := s.Pool.Exec(ctx, `
		INSERT INTO email_events (email, event, provider_id, detail)
		VALUES ($1, $2, NULLIF($3, ''), COALESCE($4::jsonb, '{}'::jsonb))
		ON CONFLICT (provider_id, event) WHERE provider_id IS NOT NULL DO NOTHING`,
		email, event, providerID, detailJSON)
	if err != nil {
		return "", fmt.Errorf("record email event: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "duplicate", nil
	}

	switch event {
	case "bounce", "complaint":
		if err := s.Suppress(ctx, email, event, providerID); err != nil {
			return "", err
		}
		return "suppressed", nil
	case "delivered":
		// A delivery proves the address works; clear a suppression that came
		// from a transient bounce, but never a complaint or a manual block.
		if _, err := s.Pool.Exec(ctx, `
			DELETE FROM email_suppressions
			WHERE email = $1 AND reason IN ('bounce', 'invalid')`, email); err != nil {
			return "", fmt.Errorf("clear suppression: %w", err)
		}
		return "delivered", nil
	default:
		return "recorded", nil
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
