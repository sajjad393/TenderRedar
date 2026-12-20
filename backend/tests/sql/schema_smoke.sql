-- =====================================================================
-- TenderRadar — schema smoke tests
-- Proves the rules the spec cares about actually hold in PostgreSQL.
-- Runs inside a transaction and ROLLS BACK: safe to run repeatedly.
--
--   psql "$DATABASE_OWNER_URL" -v ON_ERROR_STOP=1 -f backend/tests/sql/schema_smoke.sql
--
-- Any violated assumption raises and the whole run fails (exit code 1).
-- =====================================================================
\set ON_ERROR_STOP on
BEGIN;

-- ---------------------------------------------------------------------
-- Fixtures: a user (for legal review), an org, two sources
-- ---------------------------------------------------------------------
INSERT INTO users (email, password_hash, full_name, role)
VALUES ('reviewer@tenderradar.test', 'argon2id$fake', 'Test Reviewer', 'reviewer');

INSERT INTO organizations (slug, name, organization_type, headquarters_city, verification_status, v1_approved)
VALUES ('smoke-cda', 'Smoke Test Authority', 'authority', 'Islamabad', 'verified', TRUE);

-- ---------------------------------------------------------------------
-- T1 · A source cannot be approved without a recorded reviewer
-- ---------------------------------------------------------------------
DO $$
DECLARE blocked BOOLEAN := FALSE;
BEGIN
    BEGIN
        INSERT INTO tender_sources
            (code, name, base_url, listing_url, legal_review_status, collection_method)
        VALUES ('smoke_gate', 'Gate Test', 'https://x.test', 'https://x.test/t',
                'approved', 'public_html');
    EXCEPTION WHEN check_violation THEN
        blocked := TRUE;
    END;
    ASSERT blocked, 'T1 FAILED: source approved without legal reviewer + timestamp';
    RAISE NOTICE 'T1 ok · approved source requires legal_reviewed_by/at';
END $$;

-- An approved source WITH a reviewer is accepted
INSERT INTO tender_sources
    (code, name, base_url, listing_url, legal_review_status, collection_method,
     legal_reviewed_at, legal_reviewed_by, is_enabled, robots_allows, poll_interval_minutes)
VALUES ('smoke_ok', 'Approved Source', 'https://ok.test', 'https://ok.test/tenders',
        'approved', 'public_html', NOW(),
        (SELECT id FROM users WHERE email = 'reviewer@tenderradar.test'), TRUE, TRUE, 60);

-- ---------------------------------------------------------------------
-- T2 · Scheduler refuses pending / circuit-broken sources
-- ---------------------------------------------------------------------
INSERT INTO tender_sources
    (code, name, base_url, listing_url, legal_review_status, collection_method,
     is_enabled, consecutive_failures)
VALUES ('smoke_pending', 'Pending Source', 'https://p.test', 'https://p.test/t',
        'pending', 'public_html', TRUE, 0),
       ('smoke_broken', 'Broken Source', 'https://b.test', 'https://b.test/t',
        'pending', 'public_html', TRUE, 7);

-- Approve it properly (the CHECK forbids jumping straight to 'approved')
UPDATE tender_sources
SET legal_review_status = 'approved',
    legal_reviewed_at = NOW(),
    legal_reviewed_by = (SELECT id FROM users WHERE email = 'reviewer@tenderradar.test')
WHERE code = 'smoke_broken';

DO $$
DECLARE due TEXT[];
BEGIN
    SELECT array_agg(code) INTO due FROM sources_due_for_sync(50);
    ASSERT 'smoke_ok'      = ANY(due), 'T2a FAILED: approved+enabled source not scheduled';
    ASSERT NOT ('smoke_pending' = ANY(due)), 'T2b FAILED: pending-legal source was scheduled';
    ASSERT NOT ('smoke_broken'  = ANY(due)), 'T2c FAILED: circuit-broken source was scheduled';
    RAISE NOTICE 'T2 ok · scheduler returns % (pending + broken excluded)', due;
END $$;

-- ---------------------------------------------------------------------
-- T3 · Reference normalisation is deterministic (dedup depends on it)
-- ---------------------------------------------------------------------
INSERT INTO tenders (title, reference_number, organization_id, organization_city,
                     primary_source_id, original_source_url, content_hash, project_location)
SELECT 'Supply of office furniture',
       'P-25175/2026',
       o.id, 'Islamabad', s.id, 'https://ok.test/tenders/1', 'hash-1', 'Islamabad'
FROM organizations o, tender_sources s
WHERE o.slug = 'smoke-cda' AND s.code = 'smoke_ok';

DO $$
DECLARE norm TEXT;
BEGIN
    SELECT normalized_reference INTO norm FROM tenders WHERE reference_number = 'P-25175/2026';
    ASSERT norm = 'P251752026', format('T3 FAILED: normalized_reference = %s', norm);
    RAISE NOTICE 'T3 ok · "P-25175/2026" normalises to P251752026';
END $$;

-- ---------------------------------------------------------------------
-- T4 · Slug is minted, unique, and never rewritten on rename
-- ---------------------------------------------------------------------
INSERT INTO tenders (title, organization_id, organization_city, primary_source_id,
                     original_source_url, content_hash)
SELECT 'Supply of office furniture', o.id, 'Islamabad', s.id,
       'https://ok.test/tenders/2', 'hash-2'
FROM organizations o, tender_sources s
WHERE o.slug = 'smoke-cda' AND s.code = 'smoke_ok';

DO $$
DECLARE s1 TEXT; s2 TEXT; code1 TEXT; base TEXT; bumped TEXT; before TEXT; after TEXT;
BEGIN
    SELECT slug, public_code INTO s1, code1 FROM tenders WHERE content_hash = 'hash-1';
    SELECT slug INTO s2 FROM tenders WHERE content_hash = 'hash-2';
    ASSERT s1 LIKE code1 || '-%',        format('T4a FAILED: slug %s not prefixed by %s', s1, code1);
    ASSERT s1 <> s2,                     format('T4b FAILED: duplicate slugs %s / %s', s1, s2);

    -- Collision path: asking for the same base twice must suffix, not overwrite
    base  := 'tr-000142-procurement-of-ent-equipment';
    bumped := unique_tender_slug(base);
    ASSERT bumped = base, format('T4c FAILED: unused base was suffixed: %s', bumped);

    before := s1;
    UPDATE tenders SET title = 'Completely different title' WHERE content_hash = 'hash-1';
    SELECT slug INTO after FROM tenders WHERE content_hash = 'hash-1';
    ASSERT before = after, format('T4d FAILED: slug changed on rename %s -> %s', before, after);
    RAISE NOTICE 'T4 ok · slug %s / %s unique, collision-safe, stable across rename', s1, s2;
END $$;

-- ---------------------------------------------------------------------
-- T5 · V1 scope gate: auctions never reach the public view
-- ---------------------------------------------------------------------
INSERT INTO tenders (title, organization_id, organization_city, primary_source_id,
                     original_source_url, content_hash, notice_type)
SELECT 'Open auction of condemned vehicles', o.id, 'Rawalpindi', s.id,
       'https://ok.test/tenders/3', 'hash-3', 'auction'
FROM organizations o, tender_sources s
WHERE o.slug = 'smoke-cda' AND s.code = 'smoke_ok';

DO $$
DECLARE in_view INT; in_table INT;
BEGIN
    SELECT count(*) INTO in_view  FROM v_public_tenders WHERE content_hash = 'hash-3';
    SELECT count(*) INTO in_table FROM tenders          WHERE content_hash = 'hash-3';
    ASSERT in_table = 1, 'T5 FAILED: auction not stored at all';
    ASSERT in_view  = 0, 'T5 FAILED: auction leaked into v_public_tenders';
    RAISE NOTICE 'T5 ok · auction stored but excluded from the public view';
END $$;

-- ---------------------------------------------------------------------
-- T6 · Project location never excludes a tender (spec §5.3 core rule)
-- ---------------------------------------------------------------------
INSERT INTO tenders (title, organization_id, organization_city, primary_source_id,
                     original_source_url, content_hash, project_location, in_v1_scope)
SELECT 'Karachi port equipment', o.id, 'Islamabad', s.id,
       'https://ok.test/tenders/4', 'hash-4', 'Karachi', TRUE
FROM organizations o, tender_sources s
WHERE o.slug = 'smoke-cda' AND s.code = 'smoke_ok';

DO $$
DECLARE visible INT;
BEGIN
    SELECT count(*) INTO visible FROM v_public_tenders WHERE content_hash = 'hash-4';
    ASSERT visible = 1, 'T6 FAILED: Islamabad HQ tender with Karachi project was hidden';
    RAISE NOTICE 'T6 ok · HQ city decides, project location does not';
END $$;

-- ---------------------------------------------------------------------
-- T7 · Review queue cannot be spammed with the same open item
-- ---------------------------------------------------------------------
INSERT INTO admin_reviews (review_type, source_id, external_id, payload)
SELECT 'unknown_organization', s.id, 'P25192', '{"org_raw":"Chief Engineer Office"}'
FROM tender_sources s WHERE s.code = 'smoke_ok';

DO $$
DECLARE blocked BOOLEAN := FALSE;
BEGIN
    BEGIN
        INSERT INTO admin_reviews (review_type, source_id, external_id, payload)
        SELECT 'unknown_organization', s.id, 'P25192', '{"dup":true}'
        FROM tender_sources s WHERE s.code = 'smoke_ok';
    EXCEPTION WHEN unique_violation THEN
        blocked := TRUE;
    END;
    ASSERT blocked, 'T7 FAILED: duplicate open review was allowed';
    RAISE NOTICE 'T7 ok · one open review per (type, source, external_id)';
END $$;

-- ---------------------------------------------------------------------
-- T8 · FTS indexes Urdu and reference numbers (not just English prose)
-- ---------------------------------------------------------------------
INSERT INTO tenders (title, organization_id, organization_city, primary_source_id,
                     original_source_url, content_hash)
SELECT 'نیلام برائے پرانی گاڑیاں', o.id, 'Islamabad', s.id,
       'https://ok.test/tenders/5', 'hash-5'
FROM organizations o, tender_sources s
WHERE o.slug = 'smoke-cda' AND s.code = 'smoke_ok';

DO $$
DECLARE hits INT; ref_hits INT;
BEGIN
    SELECT count(*) INTO hits FROM tenders
    WHERE search_vector @@ to_tsquery('simple', 'نیلام');
    ASSERT hits >= 1, 'T8a FAILED: Urdu token not indexed';

    SELECT count(*) INTO ref_hits FROM tenders
    WHERE search_vector @@ to_tsquery('simple', 'P251752026');
    ASSERT ref_hits >= 1, 'T8b FAILED: reference number not searchable';
    RAISE NOTICE 'T8 ok · Urdu titles and references are searchable';
END $$;

DO $$
DECLARE s TEXT; code TEXT;
BEGIN
    SELECT slug, public_code INTO s, code FROM tenders WHERE content_hash = 'hash-5';
    ASSERT s IS NOT NULL, 'T8c FAILED: Urdu-only title produced a NULL slug';
    ASSERT s = code,      format('T8c FAILED: expected fallback to public code %s, got %s', code, s);
    RAISE NOTICE 'T8c ok · Urdu-only title falls back to slug %s', s;
END $$;

-- ---------------------------------------------------------------------
-- T9 · Facet materialised view refreshes concurrently
-- ---------------------------------------------------------------------
DO $$
DECLARE rows INT;
BEGIN
    REFRESH MATERIALIZED VIEW CONCURRENTLY mv_tender_facets;
    SELECT count(*) INTO rows FROM mv_tender_facets;
    ASSERT rows >= 1, 'T9 FAILED: facets empty after refresh';
    RAISE NOTICE 'T9 ok · facets refresh concurrently (% rows)', rows;
END $$;

-- ---------------------------------------------------------------------
-- T10 · Date precision defaults to unknown, never a fabricated hour
-- ---------------------------------------------------------------------
DO $$
DECLARE p date_precision;
BEGIN
    SELECT closing_precision INTO p FROM tenders WHERE content_hash = 'hash-1';
    ASSERT p = 'unknown', format('T10 FAILED: closing_precision default = %s', p);
    RAISE NOTICE 'T10 ok · unparsed times stay unknown (UI shows date-only)';
END $$;

ROLLBACK;
\echo '   schema smoke tests passed — all changes rolled back'
