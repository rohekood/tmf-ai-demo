DROP INDEX IF EXISTS idx_outbox_pending_due;
ALTER TABLE outbox_events DROP COLUMN IF EXISTS next_attempt_at;
