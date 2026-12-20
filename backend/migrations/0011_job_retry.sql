-- 0011_job_retry.sql — automatic retry with backoff for extraction jobs.
--
-- Until now a failed extraction waited for a human: status 'failed', and the
-- only way forward was the "Run now" button. The request asks for retry as part
-- of the job lifecycle (§9/§12), and the enum already had 'retrying' with no
-- state behind it. This adds the state: when the *next* attempt is due.
--
-- Transport failures (timeout, 5xx, DNS, connection reset) are worth retrying —
-- they are transient by nature. A page that fetched fine and yielded zero
-- records is not: that is a configuration error, and hammering somebody's server
-- every two minutes will not fix a selector.

ALTER TABLE web_jobs
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ;

COMMENT ON COLUMN web_jobs.next_attempt_at IS
    'When a retry becomes due. NULL for jobs that are not waiting to retry.';

-- The worker claims queued jobs and due retries; this index keeps that lookup
-- off a sequential scan as the history grows.
CREATE INDEX IF NOT EXISTS idx_web_jobs_retry_due
    ON web_jobs (next_attempt_at)
    WHERE status = 'retrying';
