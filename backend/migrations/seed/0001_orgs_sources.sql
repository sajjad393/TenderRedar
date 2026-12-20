-- =====================================================================
-- Seed: V1 sources from the verified audit (spec §1) + starter orgs.
-- Every source starts DISABLED with legal_review_status = 'pending'.
-- The scheduler's sources_due_for_sync() ignores pending sources, so no
-- connector can hit a government portal until a human clears it.
-- =====================================================================
BEGIN;

INSERT INTO tender_sources
    (code, name, base_url, listing_url, jurisdiction, collection_method,
     legal_review_status, allow_document_copy, poll_interval_minutes, rate_limit_rpm, is_enabled)
VALUES
    ('epads',        'Federal EPADS v2.0 (PPRA)',
     'https://epads.gov.pk/', 'https://epads.gov.pk/',
     'federal', 'public_html', 'pending', FALSE, 60, 10, FALSE),

    ('epms',         'Federal EPMS / PPRA active tenders',
     'https://epms.ppra.gov.pk/', 'https://epms.ppra.gov.pk/public/tenders/active-tenders',
     'federal', 'public_html', 'pending', FALSE, 60, 10, FALSE),

    ('punjab_eproc', 'Punjab e-Procurement (eproc.punjab.gov.pk)',
     'https://eproc.punjab.gov.pk/', 'https://eproc.punjab.gov.pk/ViewTender.aspx',
     'punjab', 'public_html', 'pending', FALSE, 90, 10, FALSE),

    ('punjab_epads', 'Punjab EPADS (punjab.eprocure.gov.pk)',
     'https://punjab.eprocure.gov.pk/', 'https://punjab.eprocure.gov.pk/',
     'punjab', 'public_html', 'pending', FALSE, 90, 6, FALSE),

    ('cda',          'Capital Development Authority',
     'https://www.cda.gov.pk/', 'https://www.cda.gov.pk/tenders',
     'local', 'public_html', 'pending', TRUE, 120, 10, FALSE),

    ('rda',          'Rawalpindi Development Authority',
     'https://rda.gop.pk/', 'https://rda.gop.pk/tenders',
     'local', 'public_html', 'pending', TRUE, 120, 10, FALSE),

    ('mci',          'Metropolitan Corporation Islamabad',
     'https://mci.gov.pk/', 'https://mci.gov.pk/',
     'local', 'headless_browser', 'pending', FALSE, 240, 6, FALSE),

    ('rcb',          'Rawalpindi Cantonment Board',
     'https://www.rcb.gov.pk/', 'https://www.rcb.gov.pk/',
     'local', 'public_html', 'pending', FALSE, 240, 6, FALSE),

    ('nust',         'NUST Tenders',
     'https://nust.edu.pk/', 'https://nust.edu.pk/tender/',
     'institutional', 'public_html', 'pending', TRUE, 180, 10, FALSE),

    ('pims',         'PIMS Hospital Notices',
     'https://www.pims.gov.pk/', 'https://www.pims.gov.pk/tenders-notices.php',
     'institutional', 'headless_browser', 'pending', TRUE, 180, 6, FALSE),

    ('fjwu',         'Fatima Jinnah Women University',
     'https://www.fjwu.edu.pk/', 'https://www.fjwu.edu.pk/tender-notices/',
     'institutional', 'public_html', 'pending', FALSE, 240, 6, FALSE),

    ('manual',       'Admin CSV/JSON import',
     'internal', 'internal',
     'institutional', 'manual_import', 'pending', FALSE, 1440, 1, TRUE)
ON CONFLICT (code) DO NOTHING;

-- The internal import channel fetches nothing external, but 0003 still
-- requires a recorded review timestamp before a source may be 'approved'.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_name = 'tender_sources' AND column_name = 'legal_reviewed_at') THEN
        UPDATE tender_sources
        SET legal_review_status = 'approved',
            legal_reviewed_at = NOW(),
            legal_notes = COALESCE(legal_notes,
                'Internal CSV/JSON import — no external fetch, no legal gate required.')
        WHERE collection_method = 'manual_import';
    END IF;
END $$;

-- Starter organizations (Islamabad / Rawalpindi HQ only). Expand to 30-50
-- during Sprint 1 and verify each against its official site.
INSERT INTO organizations
    (slug, name, organization_type, headquarters_city, official_website, procurement_url,
     verification_status, v1_approved, verified_at)
VALUES
    ('capital-development-authority', 'Capital Development Authority', 'authority', 'Islamabad',
     'https://www.cda.gov.pk/', 'https://www.cda.gov.pk/tenders', 'verified', TRUE, NOW()),
    ('metropolitan-corporation-islamabad', 'Metropolitan Corporation Islamabad', 'municipal', 'Islamabad',
     'https://mci.gov.pk/', NULL, 'pending', FALSE, NULL),
    ('pims', 'Pakistan Institute of Medical Sciences', 'hospital', 'Islamabad',
     'https://www.pims.gov.pk/', 'https://www.pims.gov.pk/tenders-notices.php', 'pending', FALSE, NULL),
    ('nust', 'National University of Sciences and Technology', 'university', 'Islamabad',
     'https://nust.edu.pk/', 'https://nust.edu.pk/tender/', 'verified', TRUE, NOW()),
    ('rawalpindi-development-authority', 'Rawalpindi Development Authority', 'authority', 'Rawalpindi',
     'https://rda.gop.pk/', 'https://rda.gop.pk/tenders', 'verified', TRUE, NOW()),
    ('rawalpindi-cantonment-board', 'Rawalpindi Cantonment Board', 'cantonment', 'Rawalpindi',
     'https://www.rcb.gov.pk/', NULL, 'pending', FALSE, NULL),
    ('municipal-corporation-rawalpindi', 'Municipal Corporation Rawalpindi', 'municipal', 'Rawalpindi',
     NULL, NULL, 'pending', FALSE, NULL),
    ('fatima-jinnah-women-university', 'Fatima Jinnah Women University', 'university', 'Rawalpindi',
     'https://www.fjwu.edu.pk/', 'https://www.fjwu.edu.pk/tender-notices/', 'pending', FALSE, NULL)
ON CONFLICT (slug) DO NOTHING;

-- Aliases that MUST resolve (audit §1: cross-portal naming chaos)
INSERT INTO organization_aliases (organization_id, alias, normalized_alias, source_hint)
SELECT o.id, v.alias, lower(regexp_replace(v.alias, '[^a-z0-9 ]', '', 'gi')), v.hint
FROM (VALUES
    ('rawalpindi-cantonment-board', 'RHQ Rawalpindi', 'epads'),
    ('rawalpindi-cantonment-board', 'Rawalpindi Cantt Board', 'epads'),
    ('rawalpindi-cantonment-board', 'Cantonment General Hospital', 'epads'),
    ('municipal-corporation-rawalpindi', 'Rawalpindi Municipal Corporation', 'punjab_eproc'),
    ('municipal-corporation-rawalpindi', 'MCR', 'punjab_eproc'),
    ('rawalpindi-development-authority', 'RDA', 'punjab_eproc'),
    ('capital-development-authority', 'CDA', 'cda')
) AS v(slug, alias, hint)
JOIN organizations o ON o.slug = v.slug
ON CONFLICT (normalized_alias) DO NOTHING;

COMMIT;
