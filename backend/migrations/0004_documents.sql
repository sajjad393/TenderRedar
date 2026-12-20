-- 0004_documents.sql — Phase 5: document pipeline
--
-- Adds the constraints the Phase 5 code relies on. The table itself has existed
-- since 0001; what was missing was a natural key (so re-ingesting a notice does
-- not create duplicates) and CHECK constraints that make the status vocabularies
-- explicit, because these columns are plain TEXT and a typo would otherwise be
-- invisible.

-- One row per (tender, url, version). Re-fetching the same document updates the
-- row instead of stacking copies; a *changed* file at the same URL is a new
-- version and gets its own row.
CREATE UNIQUE INDEX IF NOT EXISTS uq_docs_tender_url_version
    ON tender_documents (tender_id, original_url, version_no);

ALTER TABLE tender_documents
    ADD CONSTRAINT chk_docs_scan_status
        CHECK (scan_status IN ('pending', 'clean', 'infected', 'skipped')) NOT VALID,
    ADD CONSTRAINT chk_docs_ocr_status
        CHECK (ocr_status IN ('not_needed', 'pending', 'done', 'failed', 'unavailable')) NOT VALID,
    ADD CONSTRAINT chk_docs_fetch_status
        CHECK (fetch_status IN ('ok', 'pending', 'failed', 'forbidden', 'not_found')) NOT VALID,
    ADD CONSTRAINT chk_docs_doc_type
        CHECK (doc_type IN ('notice', 'bidding_doc', 'corrigendum', 'boq', 'advertisement')) NOT VALID;

ALTER TABLE tender_documents VALIDATE CONSTRAINT chk_docs_scan_status;
ALTER TABLE tender_documents VALIDATE CONSTRAINT chk_docs_ocr_status;
ALTER TABLE tender_documents VALIDATE CONSTRAINT chk_docs_fetch_status;
ALTER TABLE tender_documents VALIDATE CONSTRAINT chk_docs_doc_type;

-- Review queue lookups ("is this exact document already queued?") filter by
-- tender + url, which is what the document pipeline asks for.
CREATE INDEX IF NOT EXISTS idx_reviews_tender_open
    ON admin_reviews (tender_id) WHERE status = 'open';
