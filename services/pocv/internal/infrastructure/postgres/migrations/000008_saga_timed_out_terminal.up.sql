-- TIMED_OUT (the saga monitor gave up on a saga pending too long) is a terminal
-- status like COMPLETED and FAILED: it must not hold the cart's single active
-- slot. Recreate the partial unique index with TIMED_OUT excluded. The status
-- column is a plain VARCHAR with no CHECK constraint, so nothing else changes.
-- Idempotent, like the other migrations.
DROP INDEX IF EXISTS uq_saga_instances_active_cart;
CREATE UNIQUE INDEX IF NOT EXISTS uq_saga_instances_active_cart
    ON saga_instances (cart_id)
    WHERE status <> 'COMPLETED' AND status <> 'FAILED' AND status <> 'TIMED_OUT';
-- Lets the monitor find stale pending sagas without scanning the table.
CREATE INDEX IF NOT EXISTS idx_saga_instances_pending_updated
    ON saga_instances (updated_at)
    WHERE status = 'PENDING' OR status = 'IN_PROGRESS';
