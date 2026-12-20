-- ---------------------------------------------------------------------------
-- 0009_alerts.sql — email digests, saved tenders and the unsubscribe path
--
-- The tables for this already exist from 0001 (saved_tenders,
-- notification_preferences, notification_deliveries). What is missing is the
-- machinery that makes them safe to actually mail from: a claimable queue, an
-- idempotency key that survives a retry, a suppression list for bounces, and
-- tokens that work without a login.
-- ---------------------------------------------------------------------------

-- ---------------------------------------------------------------------------
-- 1. The send queue needs a claim.
--
-- uq_delivery_period already makes "one digest per preference per period" true,
-- so a crashed worker cannot double-mail. What it does not give us is a way for
-- two workers to divide the queue without both sending the same row, or a
-- ceiling so a permanently failing address cannot be retried forever.
-- ---------------------------------------------------------------------------
ALTER TABLE notification_deliveries
    ADD COLUMN IF NOT EXISTS attempts        INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_attempt_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS claimed_at      TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS claimed_by      TEXT;

ALTER TABLE notification_deliveries
    DROP CONSTRAINT IF EXISTS deliveries_cadence_valid;
ALTER TABLE notification_deliveries
    ADD CONSTRAINT deliveries_cadence_valid
    CHECK (cadence IN ('instant', 'daily', 'weekly'));

-- 'sending' is the claim token. UPDATEd at claim time so a second worker's
-- "status = 'queued'" predicate excludes the row without needing a transaction
-- that spans the SMTP conversation (which could hold a lock for thirty seconds).
ALTER TABLE notification_deliveries
    DROP CONSTRAINT IF EXISTS deliveries_status_valid;
ALTER TABLE notification_deliveries
    ADD CONSTRAINT deliveries_status_valid
    CHECK (status IN ('queued', 'sending', 'sent', 'failed', 'skipped'));

CREATE INDEX IF NOT EXISTS idx_deliveries_due
    ON notification_deliveries (queued_at)
    WHERE status = 'queued';

-- A worker that dies holding a claim must not strand the row. This index makes
-- the "stuck in sending for too long" query cheap.
CREATE INDEX IF NOT EXISTS idx_deliveries_stuck
    ON notification_deliveries (claimed_at)
    WHERE status = 'sending';

-- ---------------------------------------------------------------------------
-- 2. Suppression list (spec §9.5: bounces and complaints).
--
-- Keyed on the lower-cased address, not the user: a bounce is a fact about a
-- mailbox. Someone who is suppressed must never be mailed again, including by
-- a digest that was queued before the bounce arrived — which is why the sender
-- re-checks this table, rather than trusting the queue.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS email_suppressions (
    email      TEXT PRIMARY KEY,
    reason     TEXT NOT NULL,
    detail     TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT suppressions_reason_valid
        CHECK (reason IN ('bounce', 'complaint', 'unsubscribe', 'manual', 'invalid'))
);

-- Lower-case on the way in so 'A@x.pk' and 'a@x.pk' cannot both be suppressed.
CREATE OR REPLACE FUNCTION email_suppressions_normalise() RETURNS TRIGGER AS $$
BEGIN
    NEW.email := lower(btrim(NEW.email));
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_suppressions_normalise ON email_suppressions;
CREATE TRIGGER trg_suppressions_normalise
    BEFORE INSERT OR UPDATE ON email_suppressions
    FOR EACH ROW EXECUTE FUNCTION email_suppressions_normalise();

CREATE TABLE IF NOT EXISTS email_events (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email       TEXT NOT NULL,
    event       TEXT NOT NULL,
    provider_id TEXT,
    detail      JSONB NOT NULL DEFAULT '{}'::jsonb,
    received_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT email_events_event_valid
        CHECK (event IN ('bounce', 'complaint', 'delivered', 'opened'))
);

CREATE INDEX IF NOT EXISTS idx_email_events_email ON email_events (lower(email), received_at DESC);

-- A provider retries its webhooks. The provider's own id is the natural key.
CREATE UNIQUE INDEX IF NOT EXISTS uq_email_events_provider
    ON email_events (provider_id, event)
    WHERE provider_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- 3. Preferences: one row per user (the code assumes it), and a token unique
-- enough to be an unsubscribe credential on its own.
-- ---------------------------------------------------------------------------
DELETE FROM notification_preferences a
    USING notification_preferences b
    WHERE a.user_id = b.user_id
      AND a.created_at > b.created_at;

CREATE UNIQUE INDEX IF NOT EXISTS uq_prefs_user ON notification_preferences (user_id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_prefs_unsub_token
    ON notification_preferences (unsubscribe_token)
    WHERE unsubscribe_token IS NOT NULL;

-- Filled lazily by the API for existing rows, but a fresh row should have one.
ALTER TABLE notification_preferences
    ALTER COLUMN unsubscribe_token SET DEFAULT encode(gen_random_bytes(24), 'hex');

ALTER TABLE notification_preferences
    ADD COLUMN IF NOT EXISTS last_digest_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS quiet_hours   BOOLEAN NOT NULL DEFAULT TRUE;

-- ---------------------------------------------------------------------------
-- 4. saved_tenders needs a listing path (newest first, per user).
-- ---------------------------------------------------------------------------
CREATE INDEX IF NOT EXISTS idx_saved_tenders_user
    ON saved_tenders (user_id, created_at DESC);

-- ---------------------------------------------------------------------------
-- 5. The digest query.
--
-- Expressed as a function so the matcher, the web preview and any test all run
-- the same predicate. Two rules that are easy to get wrong by hand:
--   * a preference with no criteria at all must match nothing, not everything —
--     "I signed up and got every tender in Pakistan" is a bug, not a feature;
--   * criteria within one field are OR-ed, fields are AND-ed, which is what a
--     user means by "water OR drainage, in Islamabad".
-- ---------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION matching_tenders(
    p_keywords    TEXT[],
    p_category_ids UUID[],
    p_org_ids     UUID[],
    p_cities      hq_city[],
    p_since       TIMESTAMPTZ,
    p_limit       INT DEFAULT 50
) RETURNS TABLE (
    id UUID,
    public_code TEXT,
    slug TEXT,
    title TEXT,
    organization_name TEXT,
    organization_city hq_city,
    project_location TEXT,
    closing_date TIMESTAMPTZ,
    publication_date TIMESTAMPTZ,
    matched_on TEXT
) AS $$
    WITH crit AS (
        SELECT
            coalesce(array_length(p_keywords, 1), 0)      AS n_kw,
            coalesce(array_length(p_category_ids, 1), 0)  AS n_cat,
            coalesce(array_length(p_org_ids, 1), 0)       AS n_org,
            coalesce(array_length(p_cities, 1), 0)        AS n_city
    )
    SELECT t.id, t.public_code, t.slug, t.title,
           o.name, t.organization_city, t.project_location,
           t.closing_date, t.publication_date,
           CASE
               WHEN (SELECT n_kw FROM crit) > 0 THEN 'keyword'
               WHEN (SELECT n_cat FROM crit) > 0 THEN 'category'
               WHEN (SELECT n_org FROM crit) > 0 THEN 'organization'
               ELSE 'city'
           END
    FROM tenders t
    JOIN organizations o ON o.id = t.organization_id
    CROSS JOIN crit c
    WHERE t.is_published = TRUE
      AND t.in_v1_scope = TRUE
      AND t.merged_into_id IS NULL
      AND t.status <> 'closed'
      AND (p_since IS NULL OR t.first_seen_at >= p_since)
      -- At least one criterion must be set.
      AND (c.n_kw + c.n_cat + c.n_org + c.n_city) > 0
      -- A field the user left blank is not a filter.
      AND (c.n_kw   = 0 OR EXISTS (
              SELECT 1 FROM unnest(p_keywords) kw
              WHERE kw <> ''
                AND (t.search_vector @@ plainto_tsquery('simple', kw)
                     OR t.search_vector @@ plainto_tsquery('english', kw)
                     OR t.title ILIKE '%' || kw || '%')))
      AND (c.n_cat  = 0 OR t.category_id = ANY (p_category_ids))
      AND (c.n_org  = 0 OR t.organization_id = ANY (p_org_ids))
      AND (c.n_city = 0 OR t.organization_city = ANY (p_cities))
    ORDER BY t.publication_date DESC NULLS LAST, t.first_seen_at DESC
    LIMIT greatest(p_limit, 1);
$$ LANGUAGE sql STABLE;

COMMENT ON FUNCTION matching_tenders IS
    'Alerts matcher (spec §9.2): OR within a field, AND across fields, never everything when nothing is set.';
