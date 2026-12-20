-- 0006_admin.sql — Phase 6.3: admin operations
--
-- Three additions, each closing a gap between "we can read the catalogue" and
-- "an operator can run it".

-- ---------------------------------------------------------------------------
-- 1. Merging duplicates
-- ---------------------------------------------------------------------------
-- TenderRadar's deduplicator auto-merges only when it is confident (spec §5.4);
-- everything else lands in the review queue. When a human decides two records
-- are the same, the loser must stop appearing anywhere — without being deleted,
-- because its public code may already be cited elsewhere.
ALTER TABLE tenders
    ADD COLUMN IF NOT EXISTS merged_into_id UUID REFERENCES tenders(id),
    ADD COLUMN IF NOT EXISTS merged_at     TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_tenders_merged_into
    ON tenders (merged_into_id) WHERE merged_into_id IS NOT NULL;

COMMENT ON COLUMN tenders.merged_into_id IS
    'Set when an admin merged this record into another. A merged tender is hidden from every public query and 301s to the survivor.';

-- ---------------------------------------------------------------------------
-- 2. Manual sync requests
-- ---------------------------------------------------------------------------
-- "Sync this source now" has to survive a worker restart and be visible to the
-- next person who looks, so it is a row rather than a message in Redis.
CREATE TABLE IF NOT EXISTS sync_requests (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source_id    UUID NOT NULL REFERENCES tender_sources(id) ON DELETE CASCADE,
    requested_by UUID REFERENCES users(id),
    reason       TEXT,
    status       TEXT NOT NULL DEFAULT 'queued',  -- queued | consumed | cancelled
    requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    consumed_at  TIMESTAMPTZ,
    CONSTRAINT chk_sync_request_status
        CHECK (status IN ('queued', 'consumed', 'cancelled'))
);

CREATE INDEX IF NOT EXISTS idx_sync_requests_queued
    ON sync_requests (requested_at) WHERE status = 'queued';

-- ---------------------------------------------------------------------------
-- 3. Import runs
-- ---------------------------------------------------------------------------
-- A CSV import that silently half-succeeds is worse than one that fails, so
-- each run records what it accepted, what it rejected and why.
CREATE TABLE IF NOT EXISTS import_runs (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    filename      TEXT,
    format        TEXT NOT NULL DEFAULT 'csv',   -- csv | json
    rows_total    INT  NOT NULL DEFAULT 0,
    rows_created  INT  NOT NULL DEFAULT 0,
    rows_updated  INT  NOT NULL DEFAULT 0,
    rows_rejected INT  NOT NULL DEFAULT 0,
    report        JSONB NOT NULL DEFAULT '{}'::jsonb,
    imported_by   UUID REFERENCES users(id),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

COMMENT ON TABLE import_runs IS
    'One row per CSV/JSON import with the per-row validation report (spec §6).';
