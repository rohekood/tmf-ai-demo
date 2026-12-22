-- Drops the re-send counters (a COMPENSATING saga mid-retry starts counting again
-- after a re-upgrade) and narrows the stale-saga index back to PENDING/IN_PROGRESS.
DROP INDEX IF EXISTS idx_saga_instances_pending_updated;
CREATE INDEX IF NOT EXISTS idx_saga_instances_pending_updated
    ON saga_instances (updated_at)
    WHERE status = 'PENDING' OR status = 'IN_PROGRESS';
ALTER TABLE saga_instances DROP COLUMN IF EXISTS compensation_attempts;
