-- =====================================================================
-- TenderRadar V1 — initial schema
-- Target : PostgreSQL 16 (16.4+ recommended; 17 also fine)
-- Applied: scripts/migrate.sh (psql-driven, recorded in schema_migrations)
-- Notes  : plain SQL on purpose — no ORM/migration-tool lock-in. If you
--          later adopt goose/atlas, add annotations; every statement here
--          is already StatementBegin-safe.
-- =====================================================================

BEGIN;

-- ---------------------------------------------------------------------
-- 0. Extensions
-- ---------------------------------------------------------------------
CREATE EXTENSION IF NOT EXISTS pgcrypto;    -- gen_random_uuid()
CREATE EXTENSION IF NOT EXISTS pg_trgm;     -- trigram fuzzy org/title match
CREATE EXTENSION IF NOT EXISTS unaccent;    -- diacritic-insensitive search
CREATE EXTENSION IF NOT EXISTS btree_gin;   -- composite GIN when needed

-- pg_stat_statements must be preloaded; do not fail the migration if it isn't.
DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'pg_stat_statements not available (needs shared_preload_libraries) — skipping';
END $$;

-- ---------------------------------------------------------------------
-- 1. Enumerations
-- ---------------------------------------------------------------------
CREATE TYPE org_verification_status AS ENUM ('pending', 'verified', 'rejected');
CREATE TYPE hq_city                 AS ENUM ('Islamabad', 'Rawalpindi', 'Other');
CREATE TYPE collection_method       AS ENUM ('api', 'export', 'data_sharing', 'public_html', 'headless_browser', 'manual_import');
CREATE TYPE legal_review_status     AS ENUM ('pending', 'approved', 'restricted_links_only', 'rejected');
CREATE TYPE notice_type             AS ENUM (
    'tender', 'ifb', 'rfp', 'prequalification', 'eoi',
    'corrigendum', 'extension', 'cancellation', 'retender',
    'auction', 'job', 'announcement', 'other'
);
CREATE TYPE tender_status           AS ENUM ('upcoming', 'open', 'closing_soon', 'closed', 'cancelled', 'awarded', 'retendered', 'unknown');
CREATE TYPE status_evidence         AS ENUM ('source_explicit', 'inferred_from_deadline', 'manual_override');
CREATE TYPE procurement_type        AS ENUM ('goods', 'works', 'services', 'consultancy', 'non_consultancy', 'other', 'unknown');
CREATE TYPE review_type             AS ENUM (
    'unknown_organization', 'missing_closing_date', 'conflicting_reference',
    'duplicate_candidate', 'invalid_document_link', 'uncertain_status', 'conflicting_amendment'
);
CREATE TYPE review_status           AS ENUM ('open', 'approved', 'rejected', 'resolved', 'ignored');
CREATE TYPE user_role               AS ENUM ('user', 'reviewer', 'admin');

-- ---------------------------------------------------------------------
-- 2. Shared helpers
-- ---------------------------------------------------------------------
CREATE OR REPLACE FUNCTION set_updated_at() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at := NOW();
    RETURN NEW;
END;
$$;

-- Deterministic reference normalisation used by the deduplicator:
-- "P-25175/2026" -> "P251752026". Urdu-only references collapse to NULL.
CREATE OR REPLACE FUNCTION normalize_reference(txt TEXT) RETURNS TEXT
LANGUAGE sql IMMUTABLE AS $$
    SELECT NULLIF(regexp_replace(upper(coalesce(txt, '')), '[^A-Z0-9]', '', 'g'), '');
$$;

CREATE SEQUENCE tender_public_code_seq START 1;

-- ---------------------------------------------------------------------
-- 3. Organizations
-- ---------------------------------------------------------------------
CREATE TABLE organizations (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    slug                  TEXT NOT NULL UNIQUE,
    name                  TEXT NOT NULL,
    organization_type     TEXT NOT NULL,           -- ministry, authority, hospital, university, municipal, cantonment, pse, regulatory
    headquarters_city     hq_city NOT NULL,
    headquarters_address  TEXT,
    official_website      TEXT,
    procurement_url       TEXT,
    parent_org_id         UUID REFERENCES organizations(id) ON DELETE SET NULL,
    verification_status   org_verification_status NOT NULL DEFAULT 'pending',
    v1_approved           BOOLEAN NOT NULL DEFAULT FALSE,
    is_active             BOOLEAN NOT NULL DEFAULT TRUE,
    notes                 TEXT,
    verified_at           TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT orgs_no_self_parent CHECK (parent_org_id IS DISTINCT FROM id)
);

CREATE INDEX idx_orgs_city_approved ON organizations (headquarters_city, v1_approved) WHERE is_active = TRUE;
CREATE INDEX idx_orgs_name_trgm     ON organizations USING gin (name gin_trgm_ops);
CREATE INDEX idx_orgs_parent        ON organizations (parent_org_id) WHERE parent_org_id IS NOT NULL;

CREATE TRIGGER trg_orgs_updated_at BEFORE UPDATE ON organizations
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------
-- 4. Organization aliases (cross-portal name normalisation)
-- ---------------------------------------------------------------------
CREATE TABLE organization_aliases (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id  UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    alias            TEXT NOT NULL,
    normalized_alias TEXT NOT NULL,               -- lowercase, punctuation stripped, single-spaced
    source_hint      TEXT,                        -- 'epms' | 'epads' | 'punjab_eproc' | ...
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (normalized_alias)
);

CREATE INDEX idx_org_aliases_trgm ON organization_aliases USING gin (normalized_alias gin_trgm_ops);
CREATE INDEX idx_org_aliases_org  ON organization_aliases (organization_id);

-- ---------------------------------------------------------------------
-- 5. Sources & collection governance
-- ---------------------------------------------------------------------
CREATE TABLE tender_sources (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code                  TEXT NOT NULL UNIQUE,   -- epads, epms, punjab_eproc, cda, rda, nust, pims, mci
    name                  TEXT NOT NULL,
    base_url              TEXT NOT NULL,
    listing_url           TEXT NOT NULL,
    jurisdiction          TEXT NOT NULL DEFAULT 'federal',
    collection_method     collection_method NOT NULL DEFAULT 'public_html',
    legal_review_status   legal_review_status NOT NULL DEFAULT 'pending',
    allow_document_copy   BOOLEAN NOT NULL DEFAULT FALSE,
    poll_interval_minutes INT NOT NULL DEFAULT 60,
    rate_limit_rpm        INT NOT NULL DEFAULT 10,
    is_enabled            BOOLEAN NOT NULL DEFAULT FALSE,
    last_sync_at          TIMESTAMPTZ,
    last_success_at       TIMESTAMPTZ,
    last_error            TEXT,
    consecutive_failures  INT NOT NULL DEFAULT 0,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT sources_poll_positive CHECK (poll_interval_minutes > 0),
    CONSTRAINT sources_rate_positive CHECK (rate_limit_rpm > 0)
);

CREATE INDEX idx_sources_enabled ON tender_sources (is_enabled, poll_interval_minutes) WHERE is_enabled = TRUE;

CREATE TRIGGER trg_sources_updated_at BEFORE UPDATE ON tender_sources
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE organization_sources (
    organization_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    source_id       UUID NOT NULL REFERENCES tender_sources(id) ON DELETE CASCADE,
    source_org_url  TEXT,
    is_primary      BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (organization_id, source_id)
);

CREATE TABLE source_sync_logs (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id     UUID NOT NULL REFERENCES tender_sources(id) ON DELETE CASCADE,
    job_type      TEXT NOT NULL,                  -- listing, detail, recheck, healthcheck, manual
    status        TEXT NOT NULL,                  -- running, success, partial, failed
    started_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at   TIMESTAMPTZ,
    items_fetched INT NOT NULL DEFAULT 0,
    items_created INT NOT NULL DEFAULT 0,
    items_updated INT NOT NULL DEFAULT 0,
    items_skipped INT NOT NULL DEFAULT 0,
    items_failed  INT NOT NULL DEFAULT 0,
    error_message TEXT,
    metadata      JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX idx_sync_logs_source_started ON source_sync_logs (source_id, started_at DESC);
CREATE INDEX idx_sync_logs_running        ON source_sync_logs (started_at) WHERE status = 'running';

-- Raw snapshots (bytes live in S3/MinIO/R2; this table is the index)
CREATE TABLE source_documents (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id    UUID NOT NULL REFERENCES tender_sources(id) ON DELETE CASCADE,
    external_id  TEXT NOT NULL,
    source_url   TEXT NOT NULL,
    content_type TEXT NOT NULL,                   -- text/html, application/json, application/pdf
    sha256_hash  TEXT NOT NULL,
    storage_key  TEXT,                            -- local path relative to STORAGE_ROOT,
                                                  -- e.g. 'raw/epads/2026/12/P25175/<sha>.html'
                                                  -- NULL when legal_review_status = 'restricted_links_only'
    byte_size    BIGINT,
    http_status  INT,
    fetched_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (source_id, external_id, sha256_hash)
);

CREATE INDEX idx_source_docs_lookup ON source_documents (source_id, external_id, fetched_at DESC);

-- ---------------------------------------------------------------------
-- 6. Categories
-- ---------------------------------------------------------------------
CREATE TABLE tender_categories (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    slug        TEXT NOT NULL UNIQUE,
    name        TEXT NOT NULL,
    description TEXT,
    sort_order  INT NOT NULL DEFAULT 0
);

INSERT INTO tender_categories (slug, name, sort_order) VALUES
    ('goods-and-supplies',             'Goods and Supplies',             10),
    ('construction-and-civil-works',   'Construction and Civil Works',   20),
    ('it-equipment-and-software',      'IT Equipment and Software',      30),
    ('medical-equipment-and-medicines','Medical Equipment and Medicines',40),
    ('consultancy-services',           'Consultancy Services',           50),
    ('non-consultancy-services',       'Non-Consultancy Services',       60),
    ('maintenance-and-repair',         'Maintenance and Repair',         70),
    ('transport-and-logistics',        'Transport and Logistics',        80),
    ('security-services',              'Security Services',              90),
    ('other',                          'Other Procurement',             100);

-- ---------------------------------------------------------------------
-- 7. Canonical tenders
-- ---------------------------------------------------------------------
CREATE TABLE tenders (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    public_code         TEXT NOT NULL UNIQUE
                          DEFAULT ('TR-' || lpad(nextval('tender_public_code_seq')::text, 6, '0')),
    title               TEXT NOT NULL,
    reference_number    TEXT,
    normalized_reference TEXT,
    organization_id     UUID NOT NULL REFERENCES organizations(id),
    organization_city   hq_city NOT NULL,
    issuing_office      TEXT,
    primary_source_id   UUID NOT NULL REFERENCES tender_sources(id),
    category_id         UUID REFERENCES tender_categories(id),
    procurement_type    procurement_type NOT NULL DEFAULT 'unknown',
    notice_type         notice_type NOT NULL DEFAULT 'tender',
    tender_nature       TEXT,
    procurement_method  TEXT,
    description         TEXT,
    project_location    TEXT,                     -- NEVER used for V1 exclusion
    publication_date    TIMESTAMPTZ,
    closing_date        TIMESTAMPTZ,
    closing_timezone    TEXT NOT NULL DEFAULT 'Asia/Karachi',
    bid_opening_date    TIMESTAMPTZ,
    estimated_value     NUMERIC(18,2),
    bid_security_text   TEXT,
    currency            TEXT DEFAULT 'PKR',
    status              tender_status NOT NULL DEFAULT 'open',
    status_source       status_evidence NOT NULL DEFAULT 'inferred_from_deadline',
    original_source_url TEXT NOT NULL,
    is_published        BOOLEAN NOT NULL DEFAULT TRUE,
    in_v1_scope         BOOLEAN NOT NULL DEFAULT TRUE,
    parent_tender_id    UUID REFERENCES tenders(id) ON DELETE SET NULL,
    current_version     INT NOT NULL DEFAULT 1,
    content_hash        TEXT NOT NULL,
    search_vector       TSVECTOR,
    last_verified_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT tenders_no_self_parent CHECK (parent_tender_id IS DISTINCT FROM id),
    CONSTRAINT tenders_version_positive CHECK (current_version >= 1)
);

CREATE INDEX idx_tenders_org              ON tenders (organization_id, closing_date DESC);
CREATE INDEX idx_tenders_status_closing   ON tenders (status, closing_date ASC) WHERE is_published = TRUE AND in_v1_scope = TRUE;
CREATE INDEX idx_tenders_city_cat         ON tenders (organization_city, category_id, publication_date DESC);
CREATE INDEX idx_tenders_norm_ref         ON tenders (organization_id, normalized_reference) WHERE normalized_reference IS NOT NULL;
CREATE INDEX idx_tenders_title_trgm       ON tenders USING gin (title gin_trgm_ops);
CREATE INDEX idx_tenders_fts              ON tenders USING gin (search_vector);
CREATE INDEX idx_tenders_parent           ON tenders (parent_tender_id) WHERE parent_tender_id IS NOT NULL;
CREATE INDEX idx_tenders_public_listing   ON tenders (publication_date DESC, id) WHERE is_published = TRUE AND in_v1_scope = TRUE;

CREATE TRIGGER trg_tenders_updated_at BEFORE UPDATE ON tenders
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Fill normalized_reference deterministically whenever the raw ref changes
CREATE OR REPLACE FUNCTION tenders_normalize_reference() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.reference_number IS NULL THEN
        NEW.normalized_reference := NULL;
    ELSE
        NEW.normalized_reference := normalize_reference(NEW.reference_number);
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_tenders_norm_ref
BEFORE INSERT OR UPDATE OF reference_number ON tenders
FOR EACH ROW EXECUTE FUNCTION tenders_normalize_reference();

-- Weighted FTS. English stemming for prose; 'simple' + unaccent for
-- titles/refs/offices so Urdu and proper nouns are not mangled by the
-- english dictionary.
CREATE OR REPLACE FUNCTION tenders_search_vector_update() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.search_vector :=
        setweight(to_tsvector('simple',  unaccent(COALESCE(NEW.title, ''))), 'A') ||
        -- raw ref ("P-25175/2026"), de-punctuated ref ("P251752026") and the
        -- public code ("TR-000142") are all searchable: people paste any of them.
        setweight(to_tsvector('simple',
            COALESCE(NEW.reference_number, '') || ' ' ||
            COALESCE(normalize_reference(NEW.reference_number), '') || ' ' ||
            COALESCE(NEW.normalized_reference, '') || ' ' ||
            COALESCE(NEW.public_code, '')), 'A') ||
        setweight(to_tsvector('simple',  unaccent(COALESCE(NEW.issuing_office, ''))), 'B') ||
        setweight(to_tsvector('simple',  unaccent(COALESCE(NEW.project_location, ''))), 'B') ||
        setweight(to_tsvector('english', COALESCE(NEW.description, '')), 'C');
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_tenders_fts
BEFORE INSERT OR UPDATE OF title, reference_number, issuing_office, project_location, description
ON tenders FOR EACH ROW EXECUTE FUNCTION tenders_search_vector_update();

-- ---------------------------------------------------------------------
-- 8. Multi-source provenance
-- ---------------------------------------------------------------------
CREATE TABLE tender_source_records (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tender_id        UUID NOT NULL REFERENCES tenders(id) ON DELETE CASCADE,
    source_id        UUID NOT NULL REFERENCES tender_sources(id),
    external_id      TEXT NOT NULL,               -- 'P25175' | 'TS0000083038E'
    source_url       TEXT NOT NULL,
    source_reference TEXT,
    source_org_name  TEXT,
    raw_payload      JSONB NOT NULL DEFAULT '{}'::jsonb,
    match_confidence NUMERIC(4,3) NOT NULL DEFAULT 1.000,
    match_reason     TEXT,                        -- exact_ref_same_org | doc_hash | title_trgm | manual_merge
    last_seen_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (source_id, external_id),
    CONSTRAINT tsr_confidence_range CHECK (match_confidence >= 0 AND match_confidence <= 1)
);

CREATE INDEX idx_tsr_tender ON tender_source_records (tender_id);
CREATE INDEX idx_tsr_seen   ON tender_source_records (source_id, last_seen_at DESC);

-- ---------------------------------------------------------------------
-- 9. Documents, versions, changes
-- ---------------------------------------------------------------------
CREATE TABLE tender_documents (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tender_id       UUID NOT NULL REFERENCES tenders(id) ON DELETE CASCADE,
    source_id       UUID NOT NULL REFERENCES tender_sources(id),
    doc_type        TEXT NOT NULL DEFAULT 'notice',   -- notice | bidding_doc | corrigendum | boq | advertisement
    title           TEXT,
    original_url    TEXT NOT NULL,
    storage_key     TEXT,                             -- path relative to STORAGE_ROOT, e.g.
                                                      -- 'docs/TR-000142/2/<sha>.pdf'
                                                      -- NULL when allow_document_copy = FALSE
    mime_type       TEXT,
    file_size_bytes BIGINT,
    sha256_hash     TEXT,
    scan_status     TEXT NOT NULL DEFAULT 'pending',  -- pending | clean | infected | skipped
    ocr_status      TEXT NOT NULL DEFAULT 'not_needed',
    extracted_text  TEXT,
    fetch_status    TEXT NOT NULL DEFAULT 'ok',       -- ok | failed | forbidden | not_found
    fetch_error     TEXT,
    version_no      INT NOT NULL DEFAULT 1,
    is_latest       BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_docs_tender    ON tender_documents (tender_id) WHERE is_latest = TRUE;
CREATE INDEX idx_docs_hash      ON tender_documents (sha256_hash) WHERE sha256_hash IS NOT NULL;
CREATE INDEX idx_docs_ocr_queue ON tender_documents (created_at) WHERE ocr_status = 'pending';
CREATE INDEX idx_docs_scan_q    ON tender_documents (created_at) WHERE scan_status = 'pending';

CREATE TRIGGER trg_docs_updated_at BEFORE UPDATE ON tender_documents
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE tender_versions (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tender_id   UUID NOT NULL REFERENCES tenders(id) ON DELETE CASCADE,
    version_no  INT NOT NULL,
    snapshot    JSONB NOT NULL,
    source_id   UUID REFERENCES tender_sources(id),
    captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tender_id, version_no)
);

CREATE TABLE tender_changes (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tender_id   UUID NOT NULL REFERENCES tenders(id) ON DELETE CASCADE,
    version_no  INT NOT NULL,
    field_name  TEXT NOT NULL,
    old_value   TEXT,
    new_value   TEXT,
    source_id   UUID REFERENCES tender_sources(id),
    source_url  TEXT,
    detected_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_changes_tender ON tender_changes (tender_id, detected_at DESC);

-- ---------------------------------------------------------------------
-- 10. Users (replaces Supabase Auth — see 0002_auth.sql)
-- ---------------------------------------------------------------------
CREATE TABLE users (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    email         TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,                  -- argon2id encoded string
    full_name     TEXT,
    role          user_role NOT NULL DEFAULT 'user',
    is_active     BOOLEAN NOT NULL DEFAULT TRUE,
    email_verified_at TIMESTAMPTZ,
    last_login_at TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_users_role ON users (role) WHERE is_active = TRUE;

CREATE TRIGGER trg_users_updated_at BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------
-- 11. Admin review queue
-- ---------------------------------------------------------------------
CREATE TABLE admin_reviews (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    review_type         review_type NOT NULL,
    status              review_status NOT NULL DEFAULT 'open',
    source_id           UUID REFERENCES tender_sources(id) ON DELETE SET NULL,
    tender_id           UUID REFERENCES tenders(id) ON DELETE SET NULL,
    candidate_tender_id UUID REFERENCES tenders(id) ON DELETE SET NULL,
    external_id         TEXT,
    payload             JSONB NOT NULL DEFAULT '{}'::jsonb,
    resolution_note     TEXT,
    assigned_to         UUID REFERENCES users(id) ON DELETE SET NULL,
    resolved_by         UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at         TIMESTAMPTZ
);

CREATE INDEX idx_reviews_open ON admin_reviews (review_type, status, created_at ASC) WHERE status = 'open';
CREATE INDEX idx_reviews_assigned ON admin_reviews (assigned_to) WHERE status = 'open';

-- ---------------------------------------------------------------------
-- 12. Saved tenders, notification preferences, audit
-- ---------------------------------------------------------------------
CREATE TABLE saved_tenders (
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    tender_id  UUID NOT NULL REFERENCES tenders(id) ON DELETE CASCADE,
    note       TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, tender_id)
);

CREATE TABLE notification_preferences (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    channel        TEXT NOT NULL DEFAULT 'email',
    keywords       TEXT[] NOT NULL DEFAULT '{}',
    category_ids   UUID[] NOT NULL DEFAULT '{}',
    org_ids        UUID[] NOT NULL DEFAULT '{}',
    hq_cities      hq_city[] NOT NULL DEFAULT '{}',
    digest_cadence TEXT NOT NULL DEFAULT 'daily',
    is_enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT prefs_cadence_valid CHECK (digest_cadence IN ('instant', 'daily', 'weekly'))
);

CREATE INDEX idx_prefs_enabled ON notification_preferences (is_enabled, digest_cadence) WHERE is_enabled = TRUE;

CREATE TABLE audit_logs (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    actor_id    UUID REFERENCES users(id) ON DELETE SET NULL,
    action      TEXT NOT NULL,
    entity_type TEXT NOT NULL,
    entity_id   TEXT NOT NULL,
    changes     JSONB NOT NULL DEFAULT '{}'::jsonb,
    ip_address  INET,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_audit_entity ON audit_logs (entity_type, entity_id, created_at DESC);
CREATE INDEX idx_audit_actor  ON audit_logs (actor_id, created_at DESC);

-- ---------------------------------------------------------------------
-- 13. Least-privilege grants (roles created by scripts/init/01_roles.sh)
--     App role can DML but never DDL. Migrations run as the owner.
-- ---------------------------------------------------------------------
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tenderradar_app') THEN
        GRANT USAGE ON SCHEMA public TO tenderradar_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tenderradar_app;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO tenderradar_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tenderradar_readonly') THEN
        GRANT USAGE ON SCHEMA public TO tenderradar_readonly;
        GRANT SELECT ON ALL TABLES IN SCHEMA public TO tenderradar_readonly;
    END IF;
END $$;

COMMIT;
