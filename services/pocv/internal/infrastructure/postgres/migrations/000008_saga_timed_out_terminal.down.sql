-- Fails if a cart has several TIMED_OUT sagas next to a non-terminal one (they
-- would collide in the narrower index); settle those rows before rolling back.
DROP INDEX IF EXISTS idx_saga_instances_pending_updated;
DROP INDEX IF EXISTS uq_saga_instances_active_cart;
CREATE UNIQUE INDEX IF NOT EXISTS uq_saga_instances_active_cart
    ON saga_instances (cart_id)
    WHERE status <> 'COMPLETED' AND status <> 'FAILED';
