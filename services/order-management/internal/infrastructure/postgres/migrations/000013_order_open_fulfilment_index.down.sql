-- Back to 000012's predicate (NULL excluded). Locks product_orders: fail fast.
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS idx_product_orders_fulfilment_state_created_at;
CREATE INDEX idx_product_orders_fulfilment_state_created_at ON product_orders (fulfilment_state, created_at DESC)
    WHERE fulfilment_state IS NOT NULL AND fulfilment_state <> 'completed';
