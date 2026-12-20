-- 0008_scheduler.sql — the scheduler's own bookkeeping
--
-- Three changes, all consequences of running the worker for real:
--
--   1. A tripped circuit breaker must not be a life sentence. The old
--      sources_due_for_sync() skipped any source with 5 consecutive failures
--      forever, so a portal that had a bad afternoon was never visited again
--      without a human.
--   2. A sync log needs to say which worker owned it, otherwise two workers'
--      rows are indistinguishable when one of them dies.
--   3. Retention was only expressible on the raw fetch (source_documents); the
--      copy we actually serve (tender_documents) had no window at all, so
--      "delete this after 90 days" could not be honoured.

-- --------------------------------------------------------------------------
-- 1. Circuit breaker with a recovery probe
-- --------------------------------------------------------------------------
-- The probe needs to know when the last failure was; until now only the count
-- and the free-text error were stored, and the dashboard derived a failure time
-- from the sync log, which is not the same thing as the breaker's own clock.
ALTER TABLE tender_sources ADD COLUMN IF NOT EXISTS last_failure_at TIMESTAMPTZ;
-- A source with consecutive_failures >= 5 is no longer scheduled on its normal
-- interval. Instead it is probed once per p_probe_interval (default 30 min):
-- one request to see whether the portal came back, rather than hammering a
-- downed site or abandoning it silently.
-- The old one-argument form returns fewer columns and would make
-- sources_due_for_sync(10) ambiguous, so it is replaced, not extended.
DROP FUNCTION IF EXISTS sources_due_for_sync(INT);

CREATE OR REPLACE FUNCTION sources_due_for_sync(
    p_limit INT DEFAULT 10,
    p_probe_interval INTERVAL DEFAULT '30 minutes'
)
RETURNS TABLE (
    id UUID,
    code TEXT,
    poll_interval_minutes INT,
    consecutive_failures INT,
    is_probe BOOLEAN
)
LANGUAGE sql STABLE AS $$
    SELECT s.id, s.code, s.poll_interval_minutes, s.consecutive_failures,
           (s.consecutive_failures >= 5) AS is_probe
    FROM tender_sources s
    WHERE s.is_enabled = TRUE
      AND s.legal_review_status IN ('approved', 'restricted_links_only')
      AND (
            -- healthy: due on its own schedule
            (s.consecutive_failures < 5
             AND (s.last_sync_at IS NULL
                  OR s.last_sync_at < NOW() - make_interval(mins => s.poll_interval_minutes)))
            -- tripped: due only as a probe, and only occasionally
         OR (s.consecutive_failures >= 5
             AND (s.last_failure_at IS NULL
                  OR s.last_failure_at < NOW() - p_probe_interval))
      )
    ORDER BY COALESCE(s.last_sync_at, '-infinity'::timestamptz) ASC
    LIMIT p_limit;
$$;

COMMENT ON FUNCTION sources_due_for_sync(INT, INTERVAL) IS
    'Sources to sync now. Sources with >=5 consecutive failures are probed once per p_probe_interval instead of being scheduled.';

-- --------------------------------------------------------------------------
-- 2. Which worker owned a running sync
-- --------------------------------------------------------------------------
ALTER TABLE source_sync_logs ADD COLUMN IF NOT EXISTS worker_id TEXT;

CREATE INDEX IF NOT EXISTS idx_sync_logs_running_worker
    ON source_sync_logs (worker_id, started_at)
    WHERE status = 'running';

-- --------------------------------------------------------------------------
-- 3. Retention on the copies we serve
-- --------------------------------------------------------------------------
ALTER TABLE tender_documents ADD COLUMN IF NOT EXISTS retention_until TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_tender_docs_retention
    ON tender_documents (retention_until)
    WHERE retention_until IS NOT NULL;

COMMENT ON COLUMN tender_documents.retention_until IS
    'When set, the served copy and its file are deleted after this moment. NULL means keep while the tender is published.';
