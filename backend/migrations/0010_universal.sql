-- ---------------------------------------------------------------------------
-- 0010_universal.sql — user-registered websites, extraction jobs, flexible
-- extracted records, and export history.
--
-- Why new tables instead of extending tender_sources:
--
--   * tender_sources is operator-owned and governed by the legal-review
--     constraint (sources_legal_requires_review): no source may be enabled
--     without a recorded reviewer. A subscriber registering a real-estate site
--     is not asking for the tender legal process, and letting them insert rows
--     there would let an unvetted site push into the public tender directory.
--   * the tender schema is deliberately rigid (fixed columns, enums, dedup
--     tiers). Unrelated records have unknown fields, which is what JSONB is for.
--
-- Sharing the same components (users, roles, audit, storage, scheduler,
-- sources.Client for fetching) is the reuse; sharing a table would be the
-- mistake.
-- ---------------------------------------------------------------------------

-- ---------------------------------------------------------------------------
-- 1. Enums
-- ---------------------------------------------------------------------------
CREATE TYPE web_extract_method AS ENUM
    ('html', 'json_api', 'rss', 'xml', 'csv', 'xlsx', 'pdf_text', 'manual');

CREATE TYPE web_site_status AS ENUM
    ('draft', 'ready', 'active', 'paused', 'blocked', 'failed');

CREATE TYPE web_record_status AS ENUM
    ('published', 'pending_classification', 'duplicate', 'rejected');

CREATE TYPE web_job_status AS ENUM
    ('queued', 'running', 'completed', 'partial_success', 'failed', 'cancelled', 'retrying');

CREATE TYPE web_job_trigger AS ENUM ('schedule', 'manual', 'test', 'import');

CREATE TYPE export_format AS ENUM ('pdf', 'csv', 'xlsx');

-- The review queue is reused rather than duplicated, so it needs a value for
-- "a record nobody could classify". ADD VALUE is additive and, since PG12, can
-- run inside the migration transaction as long as it is not used in the same
-- one — this file does not insert any.
ALTER TYPE review_type ADD VALUE IF NOT EXISTS 'classification_review';

-- ---------------------------------------------------------------------------
-- 2. Registered websites
-- ---------------------------------------------------------------------------
CREATE TABLE web_sites (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id              UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name                  TEXT NOT NULL,
    base_url              TEXT NOT NULL,
    domain                TEXT NOT NULL,                 -- lower-case host, the allowlist key
    category_hint         TEXT NOT NULL DEFAULT 'other', -- classifier prior, never the decision
    status                web_site_status NOT NULL DEFAULT 'draft',
    notes                 TEXT,
    poll_interval_minutes INT NOT NULL DEFAULT 60,
    max_pages_per_job     INT NOT NULL DEFAULT 20,
    request_delay_seconds INT NOT NULL DEFAULT 5,
    rate_limit_rpm        INT NOT NULL DEFAULT 10,
    respect_robots        BOOLEAN NOT NULL DEFAULT TRUE,
    last_run_at           TIMESTAMPTZ,
    last_success_at       TIMESTAMPTZ,
    next_run_at           TIMESTAMPTZ,
    last_error            TEXT,
    consecutive_failures  INT NOT NULL DEFAULT 0,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT web_sites_poll_positive  CHECK (poll_interval_minutes > 0),
    CONSTRAINT web_sites_pages_positive CHECK (max_pages_per_job > 0 AND max_pages_per_job <= 100),
    CONSTRAINT web_sites_rate_positive  CHECK (rate_limit_rpm > 0 AND rate_limit_rpm <= 60),
    CONSTRAINT web_sites_delay_sane     CHECK (request_delay_seconds >= 0 AND request_delay_seconds <= 120)
);

-- One registration per domain per owner: two registrations of the same site
-- would double every request we make to it.
CREATE UNIQUE INDEX uq_web_sites_owner_domain ON web_sites (owner_id, domain);
CREATE INDEX idx_web_sites_due ON web_sites (next_run_at) WHERE status = 'active';

CREATE TRIGGER trg_web_sites_updated_at BEFORE UPDATE ON web_sites
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------------
-- 3. Extraction targets — one row per listing URL / feed / API endpoint
-- ---------------------------------------------------------------------------
CREATE TABLE web_site_targets (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id        UUID NOT NULL REFERENCES web_sites(id) ON DELETE CASCADE,
    label          TEXT,
    url            TEXT NOT NULL,
    method         web_extract_method NOT NULL DEFAULT 'html',
    -- config is the whole extraction spec (selectors, field mappings,
    -- pagination, detail rules). Versioned so a job always runs the spec that
    -- was approved, even if someone edits it mid-run.
    config         JSONB NOT NULL DEFAULT '{}'::jsonb,
    config_version INT NOT NULL DEFAULT 0,
    is_active      BOOLEAN NOT NULL DEFAULT FALSE,
    approved_at    TIMESTAMPTZ,
    approved_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    last_run_at    TIMESTAMPTZ,
    last_error     TEXT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT targets_active_needs_approval CHECK (NOT is_active OR approved_at IS NOT NULL)
);

CREATE UNIQUE INDEX uq_web_targets_site_url ON web_site_targets (site_id, url);
CREATE INDEX idx_web_targets_site ON web_site_targets (site_id);

CREATE TRIGGER trg_web_targets_updated_at BEFORE UPDATE ON web_site_targets
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------------
-- 4. Jobs and their logs
--
-- One active job per target: the unique partial index is the concurrency
-- control, not application code that can be forgotten under load.
-- ---------------------------------------------------------------------------
CREATE TABLE web_jobs (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id         UUID NOT NULL REFERENCES web_sites(id) ON DELETE CASCADE,
    target_id       UUID REFERENCES web_site_targets(id) ON DELETE SET NULL,
    triggered_by    web_job_trigger NOT NULL DEFAULT 'schedule',
    status          web_job_status NOT NULL DEFAULT 'queued',
    requested_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    attempt         INT NOT NULL DEFAULT 1,
    config_version  INT,
    started_at      TIMESTAMPTZ,
    finished_at     TIMESTAMPTZ,
    pages_fetched   INT NOT NULL DEFAULT 0,
    records_seen    INT NOT NULL DEFAULT 0,
    records_created INT NOT NULL DEFAULT 0,
    records_updated INT NOT NULL DEFAULT 0,
    records_skipped INT NOT NULL DEFAULT 0,
    records_failed  INT NOT NULL DEFAULT 0,
    error_message   TEXT,
    metadata        JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX uq_web_jobs_active_target
    ON web_jobs (target_id) WHERE status IN ('queued', 'running', 'retrying');
CREATE INDEX idx_web_jobs_site_started ON web_jobs (site_id, created_at DESC);
CREATE INDEX idx_web_jobs_recent ON web_jobs (status, created_at DESC);

CREATE TABLE web_job_logs (
    id       BIGSERIAL PRIMARY KEY,
    job_id   UUID NOT NULL REFERENCES web_jobs(id) ON DELETE CASCADE,
    at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    level    TEXT NOT NULL DEFAULT 'info',
    message  TEXT NOT NULL,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX idx_web_job_logs_job ON web_job_logs (job_id, at);

-- ---------------------------------------------------------------------------
-- 5. Extracted records
--
-- `fields` is the record as extracted: keys come from the site's config, so no
-- two sites need to agree on a schema. `raw` keeps the source object for
-- replay, exactly like source_documents keeps the bytes for tender parsers.
-- ---------------------------------------------------------------------------
CREATE TABLE web_records (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id       UUID NOT NULL REFERENCES web_sites(id) ON DELETE CASCADE,
    target_id     UUID REFERENCES web_site_targets(id) ON DELETE SET NULL,
    job_id        UUID REFERENCES web_jobs(id) ON DELETE SET NULL,
    external_id   TEXT,
    canonical_url TEXT NOT NULL,
    source_url    TEXT NOT NULL,
    title         TEXT,
    category      TEXT NOT NULL DEFAULT 'other',
    classified_by TEXT NOT NULL DEFAULT 'rules',
    confidence    NUMERIC(3, 2),
    status        web_record_status NOT NULL DEFAULT 'published',
    fields        JSONB NOT NULL DEFAULT '{}'::jsonb,
    raw           JSONB,
    content_hash  TEXT NOT NULL,
    version       INT NOT NULL DEFAULT 1,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    tender_id     UUID REFERENCES tenders(id) ON DELETE SET NULL,
    merged_into_id UUID REFERENCES web_records(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT web_records_version_positive CHECK (version >= 1),
    CONSTRAINT web_records_no_self_merge CHECK (merged_into_id IS DISTINCT FROM id),
    CONSTRAINT web_records_category_valid CHECK (category IN (
        'tender', 'real_estate', 'product', 'job', 'news', 'event',
        'business_listing', 'education', 'government', 'other'))
);

-- Identity: the same site cannot hold the same record twice. Prefer the site's
-- own id when it has one, fall back to the canonical URL.
CREATE UNIQUE INDEX uq_web_records_external
    ON web_records (site_id, external_id) WHERE external_id IS NOT NULL AND merged_into_id IS NULL;
CREATE UNIQUE INDEX uq_web_records_canonical
    ON web_records (site_id, canonical_url) WHERE merged_into_id IS NULL;

CREATE INDEX idx_web_records_site_recent ON web_records (site_id, last_seen_at DESC);
CREATE INDEX idx_web_records_category    ON web_records (site_id, category, last_seen_at DESC);
CREATE INDEX idx_web_records_fields_gin  ON web_records USING gin (fields jsonb_path_ops);
CREATE INDEX idx_web_records_title_trgm  ON web_records USING gin (title gin_trgm_ops);
CREATE INDEX idx_web_records_fulltext    ON web_records
    USING gin (to_tsvector('simple', coalesce(title, '') || ' ' || coalesce(canonical_url, '')));
CREATE INDEX idx_web_records_pending     ON web_records (site_id) WHERE status = 'pending_classification';

CREATE TRIGGER trg_web_records_updated_at BEFORE UPDATE ON web_records
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE web_record_changes (
    id             BIGSERIAL PRIMARY KEY,
    record_id      UUID NOT NULL REFERENCES web_records(id) ON DELETE CASCADE,
    version        INT NOT NULL,
    changed_fields JSONB NOT NULL,
    job_id         UUID REFERENCES web_jobs(id) ON DELETE SET NULL,
    changed_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_web_record_changes_record ON web_record_changes (record_id, changed_at DESC);

-- ---------------------------------------------------------------------------
-- 6. Exports
-- ---------------------------------------------------------------------------
CREATE TABLE web_exports (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    site_id      UUID REFERENCES web_sites(id) ON DELETE CASCADE,
    format       export_format NOT NULL,
    filters      JSONB NOT NULL DEFAULT '{}'::jsonb,
    record_count INT NOT NULL DEFAULT 0,
    byte_size    BIGINT,
    storage_key  TEXT,
    status       TEXT NOT NULL DEFAULT 'ready',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at   TIMESTAMPTZ
);

CREATE INDEX idx_web_exports_owner ON web_exports (owner_id, created_at DESC);

-- ---------------------------------------------------------------------------
-- 7. Statement-level guard: a record can only point at a target of its own site
-- ---------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION web_records_target_matches_site() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.target_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM web_site_targets t WHERE t.id = NEW.target_id AND t.site_id = NEW.site_id
    ) THEN
        RAISE EXCEPTION 'web_records.target_id % does not belong to site %', NEW.target_id, NEW.site_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_web_records_target_site BEFORE INSERT OR UPDATE ON web_records
    FOR EACH ROW EXECUTE FUNCTION web_records_target_matches_site();
