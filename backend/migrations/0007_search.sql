-- 0007_search.sql — make the search box behave the way people type
--
-- Two problems this fixes, both found by searching the live catalogue:
--
--   1. "sector g10" found nothing, because the notice reads "Sector G-10".
--   2. "watr" found nothing, because that is a typo rather than a word.
--
-- Both are solved by comparing against a flattened form of the title, so they
-- need an index that stores that form; a per-row regexp would be a sequential
-- scan on every search.

-- The flattened haystack: lowercased, punctuation and spacing removed, so that
-- "Sector G-10", "sector g10" and "SECTOR-G-10" are the same string.
CREATE INDEX IF NOT EXISTS idx_tenders_title_flat_trgm
    ON tenders USING gin (
        regexp_replace(lower(COALESCE(title, '') || ' ' || COALESCE(reference_number, '')),
                       '[^a-z0-9]+', '', 'g') gin_trgm_ops
    );

-- Same treatment for the issuer name: people type "cda" and "CDA/PROC" and
-- expect the authority, not a pun.
CREATE INDEX IF NOT EXISTS idx_orgs_name_flat_trgm
    ON organizations USING gin (
        regexp_replace(lower(name), '[^a-z0-9]+', '', 'g') gin_trgm_ops
    );
