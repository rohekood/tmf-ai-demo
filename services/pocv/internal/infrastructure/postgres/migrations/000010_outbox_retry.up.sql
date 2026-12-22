-- Retry bookkeeping for the outbox relay: a failed publish is retried with backoff (status
-- FAILED, due once next_attempt_at has passed) until attempts reaches the worker's cap, then the
-- event becomes terminal (status DEAD) and is no longer polled. Before this migration a FAILED
-- row was never polled again; rows already FAILED get attempts = 0 and no next_attempt_at, so
-- the relay retries them once on its next poll (they were never delivered). Idempotent, like the
-- other migrations.
ALTER TABLE outbox_events
    ADD COLUMN IF NOT EXISTS attempts INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMP WITH TIME ZONE;
-- The retry poll selects FAILED rows whose next_attempt_at has passed; idx_outbox_status cannot
-- serve that range predicate. This partial index covers only the (small) FAILED set.
CREATE INDEX IF NOT EXISTS idx_outbox_events_failed_next_attempt
    ON outbox_events (next_attempt_at)
    WHERE status = 'FAILED';
