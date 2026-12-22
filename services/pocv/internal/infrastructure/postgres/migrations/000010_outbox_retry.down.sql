-- DEAD is unknown to the previous worker; fold it back into FAILED (which that worker never polls).
UPDATE outbox_events SET status = 'FAILED' WHERE status = 'DEAD';
DROP INDEX IF EXISTS idx_outbox_events_failed_next_attempt;
ALTER TABLE outbox_events
    DROP COLUMN IF EXISTS next_attempt_at,
    DROP COLUMN IF EXISTS attempts;
