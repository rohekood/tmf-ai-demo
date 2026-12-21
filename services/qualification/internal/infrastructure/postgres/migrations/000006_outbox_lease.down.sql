UPDATE outbox_events SET status = 'PENDING' WHERE status = 'IN_FLIGHT';
DROP INDEX IF EXISTS idx_outbox_events_unpublished;
CREATE INDEX IF NOT EXISTS idx_outbox_events_pending ON outbox_events (created_at) WHERE status = 'PENDING';
ALTER TABLE outbox_events DROP COLUMN IF EXISTS lease_until;
