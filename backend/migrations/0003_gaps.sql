-- =====================================================================
-- TenderRadar V1 — 0003_gaps.sql
-- Closes the functional gaps found in the schema audit (TODO Phase 1):
--   1.1 slug · 1.2 date precision · 1.3 legal review record · 1.4 retention
--   1.5 review idempotency · 1.6 notification indexes · 1.7 facets
--   1.10 verified source · 1.11 doc stats · 1.12 first_seen · 1.13 priority
-- =====================================================================

BEGIN;

-- ---------------------------------------------------------------------
-- 1.1 Canonical URL slug
--   Spec §8 mandates /tenders/TR-000142-procurement-of-ent-equipment-pims
--   Rule: the slug is minted once and never rewritten. A renamed tender
--   keeps its permalink (add a redirect row later if the title changes
--   materially) — links that rot are worse than an outdated title.
-- ---------------------------------------------------------------------
CREATE OR REPLACE FUNCTION slugify(txt TEXT) RETURNS TEXT
LANGUAGE sql STABLE AS $$
    SELECT trim(both '-' from
             regexp_replace(lower(unaccent(coalesce(txt, ''))), '[^a-z0-9]+', '-', 'g'));
$$;

-- Appends -2, -3, … until the candidate is free.
CREATE OR REPLACE FUNCTION unique_tender_slug(base TEXT, exclude_id UUID DEFAULT NULL)
RETURNS TEXT LANGUAGE plpgsql STABLE AS $$
DECLARE
    candidate TEXT := base;
    n INT := 1;
BEGIN
    LOOP
        EXIT WHEN NOT EXISTS (
            SELECT 1 FROM tenders
            WHERE slug = candidate AND (exclude_id IS NULL OR id <> exclude_id)
        );
        n := n + 1;
        candidate := base || '-' || n;
    END LOOP;
    RETURN candidate;
END;
$$;

ALTER TABLE tenders ADD COLUMN slug TEXT;

-- Backfill: <public code>-<title words>, trimmed to a sane length
UPDATE tenders
SET slug = unique_tender_slug(
        left(public_code || coalesce('-' || nullif(slugify(title), ''), ''), 96)
    )
WHERE slug IS NULL;

ALTER TABLE tenders ALTER COLUMN slug SET NOT NULL;
CREATE UNIQUE INDEX idx_tenders_slug ON tenders (slug);

-- Mint on insert only (never on update: stable permalinks)
CREATE OR REPLACE FUNCTION tenders_mint_slug() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.slug IS NULL OR NEW.slug = '' THEN
        -- Urdu/Arabic titles slugify to '' — fall back to the public code
        -- alone rather than producing NULL and violating NOT NULL.
        NEW.slug := unique_tender_slug(
            left(NEW.public_code || coalesce('-' || nullif(slugify(NEW.title), ''), ''), 96),
            NEW.id
        );
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_tenders_slug
BEFORE INSERT ON tenders
FOR EACH ROW EXECUTE FUNCTION tenders_mint_slug();

COMMENT ON COLUMN tenders.slug IS
    'Immutable SEO permalink. Never rewritten after insert — see 0003 header.';

-- ---------------------------------------------------------------------
-- 1.2 Date precision
--   Spec §5.2: a missing time component must be surfaced, not fabricated.
-- ---------------------------------------------------------------------
CREATE TYPE date_precision AS ENUM ('exact', 'date_only', 'unknown');

ALTER TABLE tenders
    ADD COLUMN publication_precision date_precision NOT NULL DEFAULT 'unknown',
    ADD COLUMN closing_precision     date_precision NOT NULL DEFAULT 'unknown';

-- Anything already stored with a time was presumably parsed with one.
UPDATE tenders SET publication_precision = 'exact' WHERE publication_date IS NOT NULL;
UPDATE tenders SET closing_precision     = 'exact' WHERE closing_date     IS NOT NULL;

COMMENT ON COLUMN tenders.closing_precision IS
    'date_only => UI must render date without a time and never show a countdown to the hour.';

-- ---------------------------------------------------------------------
-- 1.3 Legal review record on sources
--   Spec §1: approval must be recorded, not implied. Also store what the
--   robots.txt check actually said, because that decision is auditable.
-- ---------------------------------------------------------------------
ALTER TABLE tender_sources
    ADD COLUMN robots_url         TEXT,
    ADD COLUMN robots_allows      BOOLEAN,
    ADD COLUMN robots_checked_at  TIMESTAMPTZ,
    ADD COLUMN tos_url            TEXT,
    ADD COLUMN legal_notes        TEXT,
    ADD COLUMN legal_reviewed_by  UUID REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN legal_reviewed_at  TIMESTAMPTZ;

-- `manual_import` sources never fetch a website, so they are exempt.
UPDATE tender_sources
SET legal_reviewed_at = COALESCE(legal_reviewed_at, NOW()),
    legal_notes = COALESCE(legal_notes, 'Internal CSV/JSON import — no external fetch, no legal gate required.')
WHERE collection_method = 'manual_import' AND legal_review_status = 'approved';

ALTER TABLE tender_sources ADD CONSTRAINT sources_legal_requires_review
    CHECK (
        legal_review_status IN ('pending', 'rejected')
        OR (legal_reviewed_at IS NOT NULL
            AND (legal_reviewed_by IS NOT NULL OR collection_method = 'manual_import'))
    );

COMMENT ON CONSTRAINT sources_legal_requires_review ON tender_sources IS
    'No source can be approved without a recorded reviewer + timestamp (manual_import exempt).';

-- ---------------------------------------------------------------------
-- 1.4 Raw-snapshot retention
-- ---------------------------------------------------------------------
ALTER TABLE source_documents
    ADD COLUMN retention_until TIMESTAMPTZ;

CREATE INDEX idx_source_docs_retention ON source_documents (retention_until)
    WHERE retention_until IS NOT NULL;

COMMENT ON COLUMN source_documents.retention_until IS
    'Set by the ingestion pipeline (raw HTML 90d, PDFs while linked). Pruner deletes file + row after this.';

-- ---------------------------------------------------------------------
-- 1.5 Review-queue idempotency
--   Without this, every sync re-queues the same unknown organization and
--   the reviewer drowns. One OPEN review per (type, source, external id).
-- ---------------------------------------------------------------------
CREATE UNIQUE INDEX uq_review_open_per_record
    ON admin_reviews (review_type, source_id, external_id)
    WHERE status = 'open' AND external_id IS NOT NULL;

-- ---------------------------------------------------------------------
-- 1.6 Notification matching indexes (array containment lookups)
-- ---------------------------------------------------------------------
CREATE INDEX idx_prefs_keywords_gin ON notification_preferences USING gin (keywords);
CREATE INDEX idx_prefs_orgs_gin     ON notification_preferences USING gin (org_ids);
CREATE INDEX idx_prefs_cats_gin     ON notification_preferences USING gin (category_ids);
CREATE INDEX idx_prefs_cities_gin   ON notification_preferences USING gin (hq_cities);
CREATE INDEX idx_saved_tenders_tender ON saved_tenders (tender_id);

-- ---------------------------------------------------------------------
-- 1.7 Facet counts
--   /api/v1/tenders must return total + by_status + by_city + by_category.
--   Materialised so the directory page never runs four aggregates.
-- ---------------------------------------------------------------------
CREATE MATERIALIZED VIEW mv_tender_facets AS
SELECT
    organization_city,
    status,
    COALESCE(category_id, '00000000-0000-0000-0000-000000000000'::uuid) AS category_id,
    count(*)::BIGINT AS tender_count
FROM tenders
WHERE is_published = TRUE AND in_v1_scope = TRUE
GROUP BY organization_city, status, COALESCE(category_id, '00000000-0000-0000-0000-000000000000'::uuid)
WITH NO DATA;

-- Plain-column unique index: REFRESH ... CONCURRENTLY cannot use expressions.
CREATE UNIQUE INDEX idx_mv_facets_key
    ON mv_tender_facets (organization_city, status, category_id);

REFRESH MATERIALIZED VIEW mv_tender_facets;

COMMENT ON MATERIALIZED VIEW mv_tender_facets IS
    'Refresh CONCURRENTLY after each successful sync (see REFRESH in worker).';

-- ---------------------------------------------------------------------
-- 1.10 – 1.13 audit + operational columns
-- ---------------------------------------------------------------------
ALTER TABLE organizations
    ADD COLUMN verified_source_url TEXT;         -- page that proves the HQ city

ALTER TABLE tender_documents
    ADD COLUMN page_count      INT,
    ADD COLUMN extracted_chars INT;               -- lets OCR triage be a query, not a recompute

ALTER TABLE tenders
    ADD COLUMN first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW();
UPDATE tenders SET first_seen_at = created_at;

ALTER TABLE admin_reviews
    ADD COLUMN priority SMALLINT NOT NULL DEFAULT 100;  -- lower = higher priority (closing-soon first)

CREATE INDEX idx_reviews_priority ON admin_reviews (priority, created_at)
    WHERE status = 'open';

COMMIT;
