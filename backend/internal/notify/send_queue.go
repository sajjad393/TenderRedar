package notify

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// MaxAttempts is the ceiling before a delivery is given up on. Three tries over
// three passes distinguishes "the mail server was restarting" from "this address
// will never accept mail", and stops a bad row from being retried forever.
const MaxAttempts = 3

// SendResult is what one SendQueued run did.
type SendResult struct {
	Claimed    int
	Sent       int
	Failed     int
	Suppressed int
	Abandoned  int
}

// SendQueued drains the queue: claim a batch, render, send, record the outcome.
//
// Claiming is a single UPDATE with SKIP LOCKED, so two workers divide the queue
// without either one waiting, and a crash mid-send leaves the row 'queued' with
// its attempt counted — retried next pass, bounded by MaxAttempts.
func (s *Service) SendQueued(ctx context.Context, limit int) (SendResult, error) {
	var res SendResult

	// Nothing is claimed when mail is off, so the queue stays intact and the
	// attempts counter is not wasted on failures that are not the address's
	// fault (which would otherwise suppress a perfectly good subscriber).
	if s.Sender == nil || !s.Sender.Enabled() {
		return res, ErrNoTransport
	}

	deliveries, err := s.claim(ctx, limit)
	if err != nil {
		return res, err
	}
	res.Claimed = len(deliveries)

	for _, d := range deliveries {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		// Re-check suppression at send time, not queue time: a bounce can arrive
		// between the two, and mailing a known-bad address is what gets a sender
		// blocklisted.
		suppressed, err := s.IsSuppressed(ctx, d.Email)
		if err != nil {
			return res, err
		}
		if suppressed {
			if err := s.mark(ctx, d.ID, "skipped", "", "recipient is on the suppression list"); err != nil {
				return res, err
			}
			res.Suppressed++
			continue
		}

		matches, err := s.matchesForDelivery(ctx, d)
		if err != nil {
			return res, fmt.Errorf("load delivery %s: %w", d.ID, err)
		}
		if len(matches) == 0 {
			// Every tender in the window was unpublished, merged or closed
			// between queueing and sending. Sending an empty digest is worse
			// than skipping it.
			if err := s.mark(ctx, d.ID, "skipped", "", "no matches remain"); err != nil {
				return res, err
			}
			res.Abandoned++
			continue
		}
		d.Matches = matches

		// Always prefer a freshly signed token over the stored random column:
		// the column never expires, and a link that leaks in a forwarded digest
		// should stop working eventually.
		var token string
		if s.Token != nil {
			token, _ = s.Token.Sign(d.PreferenceIDString())
		}
		if token == "" {
			token = d.UnsubscribeToken
		}
		if token == "" {
			// Without a working unsubscribe link we do not send. A digest that
			// cannot be opted out of is a complaint waiting to happen.
			if err := s.mark(ctx, d.ID, "failed", "", "no unsubscribe token available"); err != nil {
				return res, err
			}
			res.Failed++
			continue
		}

		msg, err := Render(RenderInput{
			FullName:    d.FullName,
			Email:       d.Email,
			Matches:     matches,
			Window:      d.Window,
			Unsubscribe: s.BaseURL + "/alerts/unsubscribe?token=" + token,
			BaseURL:     s.BaseURL,
			Now:         s.Now(),
			Loc:         s.Loc,
			Total:       len(matches),
		})
		if err != nil {
			if err := s.mark(ctx, d.ID, "failed", "", err.Error()); err != nil {
				return res, err
			}
			res.Failed++
			continue
		}

		if s.Sender == nil {
			if err := s.mark(ctx, d.ID, "failed", "", "no mail transport configured"); err != nil {
				return res, err
			}
			res.Failed++
			continue
		}

		providerID, sendErr := s.Sender.Send(ctx, msg)
		if sendErr != nil {
			if err := s.noteFailure(ctx, d, sendErr); err != nil {
				return res, err
			}
			res.Failed++
			continue
		}
		if err := s.markSent(ctx, d.ID, providerID); err != nil {
			return res, err
		}
		res.Sent++
	}
	return res, nil
}

type claimedDelivery struct {
	ID               string
	UserID           string
	Email            string
	FullName         string
	PreferenceID     *string
	Cadence          Cadence
	Window           Window
	TenderIDs        []string
	UnsubscribeToken string
	Attempts         int
	Matches          []Match
}

// PreferenceIDString is what the token signs: the preference, not the user, so
// unsubscribing ends one rule rather than the whole account.
func (d claimedDelivery) PreferenceIDString() string {
	if d.PreferenceID != nil {
		return *d.PreferenceID
	}
	return ""
}

func (s *Service) claim(ctx context.Context, limit int) ([]claimedDelivery, error) {
	worker := s.workerID()
	rows, err := s.Pool.Query(ctx, `
		UPDATE notification_deliveries d
		SET status = 'sending',
		    claimed_at = now(),
		    claimed_by = $1,
		    attempts = d.attempts + 1,
		    last_attempt_at = now()
		WHERE d.id IN (
			SELECT id FROM notification_deliveries
			WHERE status = 'queued'
			  AND attempts < $2
			  AND queued_at <= now()
			ORDER BY queued_at
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		RETURNING d.id::text, d.user_id::text, d.cadence::text,
		          d.period_start, d.period_end, d.tender_ids::text[],
		          d.attempts,
		          (SELECT u.email FROM users u WHERE u.id = d.user_id),
		          (SELECT coalesce(u.full_name, '') FROM users u WHERE u.id = d.user_id),
		          d.preference_id::text,
		          coalesce((SELECT p.unsubscribe_token FROM notification_preferences p
		                    WHERE p.id = d.preference_id), '')`,
		worker, MaxAttempts, greatest(limit, 1))
	if err != nil {
		return nil, fmt.Errorf("claim deliveries: %w", err)
	}
	defer rows.Close()

	var out []claimedDelivery
	for rows.Next() {
		var d claimedDelivery
		var cadence string
		if err := rows.Scan(&d.ID, &d.UserID, &cadence, &d.Window.Start, &d.Window.End,
			&d.TenderIDs, &d.Attempts, &d.Email, &d.FullName, &d.PreferenceID,
			&d.UnsubscribeToken); err != nil {
			return nil, fmt.Errorf("scan delivery: %w", err)
		}
		d.Cadence = Cadence(cadence)
		if d.Email == "" {
			// The user was deleted between queueing and sending.
			if err := s.mark(ctx, d.ID, "skipped", "", "user no longer exists"); err != nil {
				return nil, err
			}
			continue
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// matchesForDelivery re-reads the tenders by id, so the email shows current
// deadlines rather than the ones captured at queue time.
func (s *Service) matchesForDelivery(ctx context.Context, d claimedDelivery) ([]Match, error) {
	if len(d.TenderIDs) == 0 {
		return nil, nil
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT t.id::text, t.public_code, t.slug, t.title, o.name,
		       t.organization_city::text, coalesce(t.project_location, ''),
		       t.closing_date, t.publication_date,
		       EXISTS (SELECT 1 FROM saved_tenders st
		               WHERE st.user_id = $2 AND st.tender_id = t.id)
		FROM tenders t
		JOIN organizations o ON o.id = t.organization_id
		WHERE t.id = ANY ($1::uuid[])
		  AND t.is_published = TRUE
		  AND t.merged_into_id IS NULL
		  AND t.status <> 'closed'
		ORDER BY t.closing_date NULLS LAST, t.publication_date DESC`,
		d.TenderIDs, d.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Match
	for rows.Next() {
		var m Match
		if err := rows.Scan(&m.ID, &m.PublicCode, &m.Slug, &m.Title, &m.Organization,
			&m.HQCity, &m.Location, &m.ClosingDate, &m.PublicationDate, &m.Saved); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Service) mark(ctx context.Context, id, status, providerID, errText string) error {
	var sentAt any
	if status == "sent" {
		sentAt = time.Now()
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE notification_deliveries
		SET status = $2,
		    provider_msg_id = NULLIF($3, ''),
		    error_message = NULLIF($4, ''),
		    sent_at = COALESCE($5::timestamptz, sent_at),
		    claimed_at = NULL,
		    claimed_by = NULL
		WHERE id = $1`, id, status, providerID, errText, sentAt)
	if err != nil {
		return fmt.Errorf("mark delivery %s %s: %w", id, status, err)
	}
	if status == "sent" {
		// The preference is satisfied by this delivery; also clear the dent made
		// by any earlier failure so the source of truth is one row, not two.
		_, _ = s.Pool.Exec(ctx, `
			UPDATE notification_preferences p
			SET last_digest_at = GREATEST(coalesce(p.last_digest_at, to_timestamp(0)), d.period_end),
			    updated_at = now()
			FROM notification_deliveries d
			WHERE d.id = $1 AND p.id = d.preference_id`, id)
	}
	return nil
}

func (s *Service) markSent(ctx context.Context, id, providerID string) error {
	return s.mark(ctx, id, "sent", providerID, "")
}

// noteFailure puts a delivery back in the queue if it has attempts left, and
// fails it permanently when it does not.
//
// A permanent failure must also disable the preference: leaving an address that
// hard-failed enabled means every future pass repeats the same mistake.
func (s *Service) noteFailure(ctx context.Context, d claimedDelivery, sendErr error) error {
	permanent := isPermanent(sendErr) || d.Attempts >= MaxAttempts
	status := "queued"
	if permanent {
		status = "failed"
	}
	if _, err := s.Pool.Exec(ctx, `
		UPDATE notification_deliveries
		SET status = $2,
		    error_message = $3,
		    claimed_at = NULL,
		    claimed_by = NULL
		WHERE id = $1`, d.ID, status, truncate(sendErr.Error(), 500)); err != nil {
		return fmt.Errorf("record send failure: %w", err)
	}
	if status == "failed" {
		if err := s.Suppress(ctx, d.Email, "bounce", truncate(sendErr.Error(), 200)); err != nil {
			s.log().Warn("could not suppress hard-failed address", "email", d.Email, "err", err)
		}
		s.log().Warn("digest failed permanently, address suppressed", "email", d.Email, "err", sendErr)
	} else {
		s.log().Warn("digest send failed, will retry", "email", d.Email,
			"attempt", d.Attempts, "err", sendErr)
	}
	return nil
}

// isPermanent classifies SMTP failures. A 5xx recipient rejection means the
// mailbox does not exist; a timeout or a 4xx means try again later.
func isPermanent(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no such user"),
		strings.Contains(msg, "mailbox unavailable"),
		strings.Contains(msg, "does not exist"),
		strings.Contains(msg, "recipient address rejected"):
		return true
	case strings.Contains(msg, "550 "), strings.Contains(msg, "551 "),
		strings.Contains(msg, "553 "), strings.Contains(msg, "554 "):
		return true
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func (s *Service) workerID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "worker"
	}
	return fmt.Sprintf("%s-%d", host, os.Getpid())
}

// log is a nil-safe logger: a Service built by a test should not need one.
func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	}
	return s.Log
}

// StuckAfter is how long a 'sending' claim may sit before it is considered
// abandoned. It is generous because an SMTP session to a slow government server
// can legitimately take a minute.
const StuckAfter = 15 * time.Minute

// ReclaimStuck returns deliveries whose sender died mid-conversation to the
// queue. Without it a crash during send leaks the email silently: the row is
// neither queued nor sent, and no future pass looks at it.
func (s *Service) ReclaimStuck(ctx context.Context) (int, error) {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE notification_deliveries
		SET status = 'queued',
		    claimed_at = NULL,
		    claimed_by = NULL,
		    error_message = COALESCE(error_message, 'sender stopped before finishing')
		WHERE status = 'sending'
		  AND claimed_at IS NOT NULL
		  AND claimed_at < now() - $1::interval`,
		fmt.Sprintf("%d seconds", int(StuckAfter.Seconds())))
	if err != nil {
		return 0, fmt.Errorf("reclaim stuck deliveries: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
