// Package notify turns "new tenders since your last digest" into an email that
// is safe to send twice, and never sends to a mailbox that bounced.
//
// The shape is deliberately two-phase: QueueDue decides *what* each subscriber
// should receive and records it in notification_deliveries under the
// (preference, period) unique index; SendQueued does the actual mailing. A crash
// between the phases loses an email, never duplicates one, and a provider retry
// hits the same row instead of inventing a second digest.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Cadence is how often a subscriber wants to hear from us.
type Cadence string

const (
	Instant Cadence = "instant"
	Daily   Cadence = "daily"
	Weekly  Cadence = "weekly"
)

// Valid reports whether c is one of the cadences the CHECK constraint allows.
func (c Cadence) Valid() bool {
	return c == Instant || c == Daily || c == Weekly
}

// Window is the half-open period a digest covers, and the key that makes it
// idempotent: (preference, period_start, period_end) is unique.
type Window struct {
	Start time.Time
	End   time.Time
}

// PeriodFor returns the window a cadence covers at the moment of a run.
//
// Daily digests close at 09:00 Asia/Karachi and cover the previous 24 hours;
// weekly ones close Monday morning and cover the previous seven days. Using a
// clock-based boundary rather than "24h since the last run" means a restart, a
// late worker or a DST-hostile host cannot shift the window and produce a
// second digest with a different key.
func PeriodFor(c Cadence, now time.Time, loc *time.Location) (Window, bool) {
	local := now.In(loc)
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)

	switch c {
	case Instant:
		// Instant means "as soon as a matcher sees it": a one-hour bucket is
		// still bucketed, because an unbounded key is no key at all.
		start := local.Truncate(time.Hour)
		return Window{Start: start, End: start.Add(time.Hour)}, true

	case Daily:
		sendAt := dayStart.Add(9 * time.Hour)
		if local.Before(sendAt) {
			// Not yet 09:00 — the digest due today belongs to yesterday.
			sendAt = sendAt.AddDate(0, 0, -1)
		}
		return Window{Start: sendAt.AddDate(0, 0, -1), End: sendAt}, true

	case Weekly:
		// Monday 09:00, the start of the working week.
		sendAt := dayStart.Add(9 * time.Hour)
		for sendAt.Weekday() != time.Monday {
			sendAt = sendAt.AddDate(0, 0, -1)
		}
		if local.Before(sendAt) {
			sendAt = sendAt.AddDate(0, 0, -7)
		}
		return Window{Start: sendAt.AddDate(0, 0, -7), End: sendAt}, true
	}
	return Window{}, false
}

// Preference is one subscriber's alert rule.
type Preference struct {
	ID               string
	UserID           string
	Email            string
	FullName         string
	Channel          string
	Keywords         []string
	CategoryIDs      []string
	OrgIDs           []string
	Cities           []string
	Cadence          Cadence
	IsEnabled        bool
	QuietHours       bool
	UnsubscribeToken string
	LastDigestAt     *time.Time
}

// HasCriteria reports whether the rule actually filters anything. An empty rule
// matches everything, so it is treated as "not subscribed" rather than mailed.
func (p Preference) HasCriteria() bool {
	return len(nonEmpty(p.Keywords)) > 0 || len(p.CategoryIDs) > 0 ||
		len(p.OrgIDs) > 0 || len(p.Cities) > 0
}

func nonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Match is one tender that satisfied a preference.
type Match struct {
	ID              string
	PublicCode      string
	Slug            string
	Title           string
	Organization    string
	HQCity          string
	Location        string
	ClosingDate     *time.Time
	PublicationDate *time.Time
	MatchedOn       string
	// Saved marks a tender the subscriber bookmarked themselves. It is listed
	// separately in the email: "a new notice matching your keywords" and "the
	// thing you saved closes on Thursday" are different kinds of news.
	Saved bool
}

// Delivery is a queued or sent digest.
type Delivery struct {
	ID               string
	UserID           string
	Email            string
	FullName         string
	PreferenceID     *string
	Cadence          Cadence
	Window           Window
	Matches          []Match
	UnsubscribeToken string
}

// Service owns the subscriber-facing side of notifications.
type Service struct {
	Pool   *pgxpool.Pool
	Log    *slog.Logger
	Now    func() time.Time
	Loc    *time.Location
	Sender Sender
	Token  *TokenSigner
	// BaseURL is the public site, used for links in emails.
	BaseURL string
	// MaxMatches caps one digest; past this the email becomes unreadable and
	// the honest move is "there are more, search the site".
	MaxMatches int
}

// NewService builds a Service with sensible defaults.
func NewService(pool *pgxpool.Pool, log *slog.Logger, sender Sender, token *TokenSigner, baseURL string) *Service {
	loc, err := time.LoadLocation("Asia/Karachi")
	if err != nil {
		loc = time.FixedZone("PKT", 5*60*60)
	}
	return &Service{
		Pool:       pool,
		Log:        log,
		Now:        time.Now,
		Loc:        loc,
		Sender:     sender,
		Token:      token,
		BaseURL:    strings.TrimRight(baseURL, "/"),
		MaxMatches: 25,
	}
}

// QueueResult is what one QueueDue run did.
type QueueResult struct {
	Considered int
	Queued     int
	Skipped    int // already delivered for this window
	Suppressed int
	Empty      int // nothing matched, so nothing to say
	Graced     int // inside quiet hours
}

// QueueDue walks the enabled preferences whose cadence is due and records one
// delivery each for the window they are owed.
//
// Quiet hours (spec-friendly default): a digest is not queued between 21:00 and
// 07:00 local. It is not dropped either — the window simply stays due, so the
// subscriber gets it in the morning instead of at midnight.
func (s *Service) QueueDue(ctx context.Context, limit int) (QueueResult, error) {
	var res QueueResult
	now := s.Now()
	local := now.In(s.Loc)

	rows, err := s.Pool.Query(ctx, `
		SELECT p.id::text, p.user_id::text, u.email, coalesce(u.full_name, ''),
		       p.channel, p.keywords, p.category_ids::text[], p.org_ids::text[],
		       p.hq_cities::text[], p.digest_cadence, p.is_enabled, p.quiet_hours,
		       coalesce(p.unsubscribe_token, ''), p.last_digest_at
		FROM notification_preferences p
		JOIN users u ON u.id = p.user_id
		WHERE p.is_enabled = TRUE
		  AND u.is_active = TRUE
		  AND p.channel = 'email'
		ORDER BY p.last_digest_at NULLS FIRST, p.created_at
		LIMIT $1`, greatest(limit, 1))
	if err != nil {
		return res, fmt.Errorf("load preferences: %w", err)
	}
	defer rows.Close()

	var prefs []Preference
	for rows.Next() {
		var p Preference
		if err := rows.Scan(&p.ID, &p.UserID, &p.Email, &p.FullName, &p.Channel,
			&p.Keywords, &p.CategoryIDs, &p.OrgIDs, &p.Cities, &p.Cadence,
			&p.IsEnabled, &p.QuietHours, &p.UnsubscribeToken, &p.LastDigestAt); err != nil {
			return res, fmt.Errorf("scan preference: %w", err)
		}
		prefs = append(prefs, p)
	}
	if err := rows.Err(); err != nil {
		return res, err
	}

	for _, p := range prefs {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		res.Considered++

		if !p.HasCriteria() {
			// Nothing selected yet: a digest would be either empty or the whole
			// country. Wait for the user to say what they want.
			res.Empty++
			continue
		}
		win, ok := PeriodFor(p.Cadence, now, s.Loc)
		if !ok {
			res.Skipped++
			continue
		}
		if p.QuietHours && inQuietHours(local) {
			res.Graced++
			continue
		}
		// Already covered? The unique index is the real guard; this just avoids
		// building a digest we know we cannot store.
		if p.LastDigestAt != nil && !p.LastDigestAt.Before(win.End) {
			res.Skipped++
			continue
		}

		queued, err := s.queueOne(ctx, p, win)
		if err != nil {
			return res, err
		}
		switch queued {
		case queuedOK:
			res.Queued++
		case queuedAlready:
			res.Skipped++
		case queuedNothing:
			res.Empty++
		}
	}
	return res, nil
}

type queueOutcome int

const (
	queuedOK queueOutcome = iota
	queuedAlready
	queuedNothing
)

// queueOne builds the match list for one subscriber and stores the delivery.
func (s *Service) queueOne(ctx context.Context, p Preference, win Window) (queueOutcome, error) {
	matches, err := s.Matches(ctx, p, win, s.MaxMatches)
	if err != nil {
		return queuedOK, fmt.Errorf("match tenders for %s: %w", p.Email, err)
	}
	if len(matches) == 0 {
		return queuedNothing, nil
	}

	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		ids = append(ids, m.ID)
	}

	// ON CONFLICT DO NOTHING against uq_delivery_period is what makes a retry,
	// a restart or a second worker harmless: the period already exists, so there
	// is nothing an operator can do to cause a duplicate email.
	tag, err := s.Pool.Exec(ctx, `
		INSERT INTO notification_deliveries
			(user_id, preference_id, channel, cadence, period_start, period_end,
			 tender_ids, item_count, status)
		VALUES ($1, $2, 'email', $3, $4, $5, $6, $7, 'queued')
		-- The index is partial, so the conflict target has to repeat its
		-- predicate. Naming it as a constraint does not work: it was created with
		-- CREATE UNIQUE INDEX, not ALTER TABLE ... ADD CONSTRAINT.
		ON CONFLICT (preference_id, period_start, period_end)
			WHERE preference_id IS NOT NULL AND period_start IS NOT NULL
		DO NOTHING`,
		p.UserID, p.ID, string(p.Cadence), win.Start, win.End, ids, len(matches))
	if err != nil {
		return queuedOK, fmt.Errorf("queue delivery: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return queuedAlready, nil
	}

	_, err = s.Pool.Exec(ctx, `
		UPDATE notification_preferences SET last_digest_at = now(), updated_at = now()
		WHERE id = $1`, p.ID)
	if err != nil {
		return queuedOK, fmt.Errorf("stamp last digest: %w", err)
	}
	return queuedOK, nil
}

// Matches returns the tenders a preference should hear about in this window,
// plus any saved tender that is closing soon (saved tenders are the user's own
// explicit interest, so they are never filtered by the criteria).
func (s *Service) Matches(ctx context.Context, p Preference, win Window, limit int) ([]Match, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id::text, public_code, slug, title, organization_name,
		       organization_city::text, coalesce(project_location, ''),
		       closing_date, publication_date, matched_on
		FROM matching_tenders($1::text[], $2::uuid[], $3::uuid[], $4::hq_city[],
		                      $5::timestamptz, $6::int)`,
		nonEmpty(p.Keywords), p.CategoryIDs, p.OrgIDs, p.Cities, win.Start, greatest(limit, 1))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Match
	seen := map[string]bool{}
	for rows.Next() {
		var m Match
		if err := rows.Scan(&m.ID, &m.PublicCode, &m.Slug, &m.Title, &m.Organization,
			&m.HQCity, &m.Location, &m.ClosingDate, &m.PublicationDate, &m.MatchedOn); err != nil {
			return nil, err
		}
		seen[m.ID] = true
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	saved, err := s.SavedClosingSoon(ctx, p.UserID, 7, 5)
	if err != nil {
		return nil, err
	}
	for _, m := range saved {
		if !seen[m.ID] {
			out = append(out, m)
			seen[m.ID] = true
		}
	}
	return out, nil
}

// SavedClosingSoon lists the subscriber's bookmarks whose deadline is close —
// the one thing a bid team actually misses.
func (s *Service) SavedClosingSoon(ctx context.Context, userID string, withinDays, limit int) ([]Match, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT t.id::text, t.public_code, t.slug, t.title, o.name,
		       t.organization_city::text, coalesce(t.project_location, ''),
		       t.closing_date, t.publication_date
		FROM saved_tenders st
		JOIN tenders t ON t.id = st.tender_id
		JOIN organizations o ON o.id = t.organization_id
		WHERE st.user_id = $1
		  AND t.is_published = TRUE
		  AND t.merged_into_id IS NULL
		  AND t.status <> 'closed'
		  AND t.closing_date IS NOT NULL
		  AND t.closing_date BETWEEN now() AND now() + make_interval(days => $2::int)
		ORDER BY t.closing_date
		LIMIT $3`, userID, withinDays, greatest(limit, 1))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Match
	for rows.Next() {
		var m Match
		if err := rows.Scan(&m.ID, &m.PublicCode, &m.Slug, &m.Title, &m.Organization,
			&m.HQCity, &m.Location, &m.ClosingDate, &m.PublicationDate); err != nil {
			return nil, err
		}
		m.Saved = true
		m.MatchedOn = "saved"
		out = append(out, m)
	}
	return out, rows.Err()
}

func inQuietHours(local time.Time) bool {
	h := local.Hour()
	return h >= 21 || h < 7
}

func greatest(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ErrSuppressed is returned when a mailbox is on the suppression list.
var ErrSuppressed = errors.New("recipient is suppressed")

// IsSuppressed reports whether an address must not be mailed.
func (s *Service) IsSuppressed(ctx context.Context, email string) (bool, error) {
	var exists bool
	err := s.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM email_suppressions WHERE email = lower(btrim($1)))`,
		email).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists, nil
}

// Suppress adds an address to the list and disables every preference that
// belongs to it, so the queue stops growing as well.
func (s *Service) Suppress(ctx context.Context, email, reason, detail string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return errors.New("empty email")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO email_suppressions (email, reason, detail)
		VALUES ($1, $2, NULLIF($3, ''))
		ON CONFLICT (email) DO UPDATE
		SET reason = EXCLUDED.reason,
		    detail = COALESCE(EXCLUDED.detail, email_suppressions.detail)`,
		email, reason, detail); err != nil {
		return fmt.Errorf("suppress %s: %w", email, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE notification_preferences p
		SET is_enabled = FALSE, updated_at = now()
		FROM users u
		WHERE u.id = p.user_id AND lower(u.email) = $1`, email); err != nil {
		return fmt.Errorf("disable preferences for %s: %w", email, err)
	}
	return tx.Commit(ctx)
}

// SendPasswordReset mails a single-use reset link.
//
// It lives here rather than in the auth package so there is exactly one place
// that knows how to talk to the mail server, and it reports failure to the
// caller: unlike a digest, a reset mail the user never receives is a support
// ticket, so the handler logs it (without telling the requester whether the
// address exists).
func (s *Service) SendPasswordReset(ctx context.Context, to, fullName, link string) error {
	if s.Sender == nil || !s.Sender.Enabled() {
		return ErrNoTransport
	}
	suppressed, err := s.IsSuppressed(ctx, to)
	if err != nil {
		return err
	}
	if suppressed {
		return ErrSuppressed
	}
	msg := RenderPasswordReset(fullName, link, 30*time.Minute, s.Now())
	msg.To = to
	_, err = s.Sender.Send(ctx, msg)
	return err
}
