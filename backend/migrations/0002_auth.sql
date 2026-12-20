-- =====================================================================
-- TenderRadar V1 — auth, notifications & ops support
-- Replaces what Supabase Auth / Supabase Realtime used to provide.
-- =====================================================================

BEGIN;

-- ---------------------------------------------------------------------
-- 1. Refresh tokens (rotating, hashed at rest)
--    Access token  = short-lived JWT (15 min), never stored server-side.
--    Refresh token = opaque 32-byte random, SHA-256 hashed in this table.
-- ---------------------------------------------------------------------
CREATE TABLE refresh_tokens (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash  TEXT NOT NULL UNIQUE,
    issued_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at  TIMESTAMPTZ NOT NULL,
    revoked_at  TIMESTAMPTZ,
    replaced_by UUID REFERENCES refresh_tokens(id) ON DELETE SET NULL,
    user_agent  TEXT,
    ip_address  INET,
    CONSTRAINT refresh_expiry_after_issue CHECK (expires_at > issued_at)
);

CREATE INDEX idx_refresh_user_active ON refresh_tokens (user_id, expires_at DESC) WHERE revoked_at IS NULL;

-- ---------------------------------------------------------------------
-- 2. One-time tokens (email verification, password reset)
-- ---------------------------------------------------------------------
CREATE TABLE email_verification_tokens (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE password_reset_tokens (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash   TEXT NOT NULL UNIQUE,
    expires_at   TIMESTAMPTZ NOT NULL,
    used_at      TIMESTAMPTZ,
    requested_ip INET,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_pwreset_user ON password_reset_tokens (user_id, created_at DESC);

-- ---------------------------------------------------------------------
-- 3. Auth throttling (row-level counter; the Go layer enforces it and
--    Redis holds the hot path — this table is the durable audit trail)
-- ---------------------------------------------------------------------
CREATE TABLE auth_attempts (
    id          BIGSERIAL PRIMARY KEY,
    email       TEXT,
    ip_address  INET,
    action      TEXT NOT NULL,                -- login | register | reset_request
    succeeded   BOOLEAN NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_auth_attempts_email ON auth_attempts (email, created_at DESC) WHERE email IS NOT NULL;
CREATE INDEX idx_auth_attempts_ip    ON auth_attempts (ip_address, created_at DESC) WHERE ip_address IS NOT NULL;

-- ---------------------------------------------------------------------
-- 4. Notification delivery log (closes the V1 gap: prefs existed but
--    nothing recorded or sent anything)
-- ---------------------------------------------------------------------
CREATE TABLE notification_deliveries (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    preference_id  UUID REFERENCES notification_preferences(id) ON DELETE SET NULL,
    channel        TEXT NOT NULL DEFAULT 'email',
    cadence        TEXT NOT NULL,              -- instant | daily | weekly
    period_start   TIMESTAMPTZ,
    period_end     TIMESTAMPTZ,
    tender_ids     UUID[] NOT NULL DEFAULT '{}',
    item_count     INT NOT NULL DEFAULT 0,
    status         TEXT NOT NULL DEFAULT 'queued', -- queued | sent | failed | skipped
    provider       TEXT,
    provider_msg_id TEXT,
    error_message  TEXT,
    queued_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at        TIMESTAMPTZ,
    CONSTRAINT deliveries_status_valid CHECK (status IN ('queued', 'sent', 'failed', 'skipped'))
);

CREATE INDEX idx_deliveries_user   ON notification_deliveries (user_id, queued_at DESC);
CREATE INDEX idx_deliveries_queued ON notification_deliveries (queued_at) WHERE status = 'queued';

-- Idempotency guard: one digest per preference per period
CREATE UNIQUE INDEX uq_delivery_period
    ON notification_deliveries (preference_id, period_start, period_end)
    WHERE preference_id IS NOT NULL AND period_start IS NOT NULL;

-- One-click unsubscribe token (signed URL target; no login required)
ALTER TABLE notification_preferences
    ADD COLUMN unsubscribe_token TEXT UNIQUE,
    ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

CREATE TRIGGER trg_prefs_updated_at BEFORE UPDATE ON notification_preferences
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------
-- 5. Convenience read views for the public API (facet + listing queries)
-- ---------------------------------------------------------------------
CREATE OR REPLACE VIEW v_public_tenders AS
SELECT
    t.id,
    t.public_code,
    t.title,
    t.reference_number,
    t.organization_id,
    o.name          AS organization_name,
    o.slug          AS organization_slug,
    t.organization_city,
    t.project_location,
    t.category_id,
    c.slug          AS category_slug,
    c.name          AS category_name,
    t.notice_type,
    t.procurement_type,
    t.status,
    t.publication_date,
    t.closing_date,
    t.original_source_url,
    t.content_hash,
    t.current_version,
    t.last_verified_at
FROM tenders t
JOIN organizations o ON o.id = t.organization_id
LEFT JOIN tender_categories c ON c.id = t.category_id
WHERE t.is_published = TRUE
  AND t.in_v1_scope  = TRUE
  AND t.notice_type NOT IN ('auction', 'job', 'other');

COMMENT ON VIEW v_public_tenders IS
    'Everything the public API and Next.js pages may show. Auctions/jobs/other are excluded here so no caller can leak them accidentally.';

-- Open/closing-soon queue used by the homepage + digest worker
CREATE OR REPLACE VIEW v_closing_soon AS
SELECT *
FROM v_public_tenders
WHERE status IN ('open', 'closing_soon')
  AND closing_date IS NOT NULL
ORDER BY closing_date ASC;

-- ---------------------------------------------------------------------
-- 6. Helper: due sources for the scheduler (respects poll interval,
--    legal gate and circuit breaker)
-- ---------------------------------------------------------------------
CREATE OR REPLACE FUNCTION sources_due_for_sync(p_limit INT DEFAULT 10)
RETURNS TABLE (id UUID, code TEXT, poll_interval_minutes INT)
LANGUAGE sql STABLE AS $$
    SELECT s.id, s.code, s.poll_interval_minutes
    FROM tender_sources s
    WHERE s.is_enabled = TRUE
      AND s.legal_review_status IN ('approved', 'restricted_links_only')
      AND s.consecutive_failures < 5
      AND (s.last_sync_at IS NULL
           OR s.last_sync_at < NOW() - make_interval(mins => s.poll_interval_minutes))
    ORDER BY COALESCE(s.last_sync_at, '-infinity'::timestamptz) ASC
    LIMIT p_limit;
$$;

COMMIT;
