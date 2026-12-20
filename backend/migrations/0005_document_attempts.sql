-- 0005_document_attempts.sql — Phase 5: bounded retries for document processing
--
-- The document queue is drained by the worker. Without an attempt counter a
-- permanently broken file (dead link, password-protected PDF, engine crash)
-- would be retried on every pass forever, and a transient failure would never
-- be retried at all. Two counters give both behaviours: retry, then stop.

ALTER TABLE tender_documents
    ADD COLUMN IF NOT EXISTS fetch_attempts SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS ocr_attempts   SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_attempt_at TIMESTAMPTZ;

-- The worker's claim query: "work that is still outstanding and not exhausted".
CREATE INDEX IF NOT EXISTS idx_docs_work_queue
    ON tender_documents (created_at)
    WHERE fetch_status IN ('pending', 'failed') OR ocr_status = 'pending';

COMMENT ON COLUMN tender_documents.fetch_attempts IS
    'Attempts to download; processing stops at 3 (see documents.Service.MaxAttempts).';
COMMENT ON COLUMN tender_documents.ocr_attempts IS
    'Attempts to extract text; a scanned PDF with no engine keeps ocr_status=unavailable.';
