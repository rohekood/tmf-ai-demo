-- Locks product_orders (ACCESS EXCLUSIVE): fail fast instead of queueing behind a long transaction.
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS idx_product_orders_fulfilment_state_created_at;
DROP INDEX IF EXISTS idx_product_orders_kind_created_at;
