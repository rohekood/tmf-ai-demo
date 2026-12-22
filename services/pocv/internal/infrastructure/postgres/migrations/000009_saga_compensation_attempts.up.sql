-- compensation_attempts counts how many times the TimeoutMonitor re-sent
-- cmd.inventory.resource.release for a COMPENSATING saga whose released reply
-- never arrived (the first send is not counted). The monitor marks the saga
-- FAILED once the counter reaches SAGA_COMPENSATION_MAX_ATTEMPTS.
-- The stale-saga partial index now also covers COMPENSATING so the monitor's
-- query stays an index scan. Idempotent, like the other migrations.
-- Note: DROP/CREATE INDEX (not CONCURRENTLY, which cannot run in golang-migrate's
-- multi-statement transaction) holds a write lock on saga_instances during the
-- build; acceptable at the current table size (see services/pocv/docs/ARCHITECTURE.md 7).
ALTER TABLE saga_instances ADD COLUMN IF NOT EXISTS compensation_attempts INTEGER NOT NULL DEFAULT 0;
DROP INDEX IF EXISTS idx_saga_instances_pending_updated;
CREATE INDEX IF NOT EXISTS idx_saga_instances_pending_updated
    ON saga_instances (updated_at)
    WHERE status = 'PENDING' OR status = 'IN_PROGRESS' OR status = 'COMPENSATING';
