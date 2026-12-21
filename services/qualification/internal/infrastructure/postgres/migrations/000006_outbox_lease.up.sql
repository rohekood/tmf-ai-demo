-- Claim-then-publish: a worker claims a batch (status IN_FLIGHT, lease_until set)
-- in a short transaction, publishes without holding any row lock, then marks the
-- rows PUBLISHED. Rows whose lease has expired are reclaimed, so a crashed or
-- stalled worker's rows are retried (at-least-once; consumers are idempotent).
ALTER TABLE outbox_events ADD COLUMN IF NOT EXISTS lease_until TIMESTAMP WITH TIME ZONE;

DROP INDEX IF EXISTS idx_outbox_events_pending;
CREATE INDEX IF NOT EXISTS idx_outbox_events_unpublished ON outbox_events (created_at) WHERE status IN ('PENDING', 'IN_FLIGHT');

COMMENT ON COLUMN outbox_events.lease_until IS 'While status is IN_FLIGHT: the claim expires then and another worker may reclaim the row';
