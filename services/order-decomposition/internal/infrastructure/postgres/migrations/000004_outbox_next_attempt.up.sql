-- The relay holds a row it could not publish (no queue bound for its routing key, or a broker
-- error) by pushing next_attempt_at into the future, and claims only rows that are due. Without
-- it, batchSize or more unroutable rows would be the oldest PENDING rows of every poll and starve
-- rows with other routing keys. Existing rows are due immediately. Idempotent.
ALTER TABLE outbox_events
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now();
-- The claim query: PENDING rows that are due, in due order; partial, so it covers only the
-- unrelayed rows.
CREATE INDEX IF NOT EXISTS idx_outbox_pending_due
    ON outbox_events (next_attempt_at, created_at)
    WHERE status = 'PENDING';
