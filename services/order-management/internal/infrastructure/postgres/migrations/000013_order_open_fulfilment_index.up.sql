-- 000012's partial fulfilment_state index excluded NULL, so it could not serve the operator's
-- fulfilmentState=open filter (ListOrders: fulfilment_state IS NULL OR IN (acknowledged, inProgress)):
-- a bare open filter walked idx_product_orders_created_at and filtered. Measured with EXPLAIN on
-- 200k orders where about 30 are open (the steady state: nearly every order is completed):
--   WHERE fulfilment_state IS NOT NULL AND <> 'completed'  open: Index Scan idx_product_orders_created_at
--                                                          + Filter (cost 6166 for LIMIT 50)
--   WHERE fulfilment_state IS NULL OR <> 'completed'       open: Index Scan on this index (cost 284)
-- failed/acknowledged/inProgress/cancelled use it in both shapes. So the predicate now admits NULL
-- (no fulfilment report yet) next to every state but 'completed'; the key columns are unchanged. The
-- index stays small: it holds only the orders that are not completed.
-- Expand only: an old binary ignores the index.
-- Size and lock: product_orders has one row per checkout (a cart snapshot, about 1 KB), so 1 million
-- orders is about 1 GB of table. This index holds only the non-completed rows (a few percent at most),
-- tens of kilobytes at today's size and at most a few MB at 1 million orders. The build is one
-- sequential scan of the table, seconds per million rows, during which writes to product_orders
-- wait. Plain CREATE INDEX, not CONCURRENTLY, because the file runs in golang-migrate's
-- multi-statement transaction (SET LOCAL needs one) where CONCURRENTLY cannot run: acceptable at
-- this size (precedent pocv 000009, MIGRATIONS.md s.3). Once product_orders passes about 5 million
-- rows, ship any further index on it as CONCURRENTLY in its own file. 000012 is merged and applied,
-- so it is not edited (MIGRATIONS.md s.2); the same estimate applies to its two plain builds.
-- lock_timeout makes the migration fail fast instead of queueing behind a long transaction.
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS idx_product_orders_fulfilment_state_created_at;
CREATE INDEX idx_product_orders_fulfilment_state_created_at ON product_orders (fulfilment_state, created_at DESC)
    WHERE fulfilment_state IS NULL OR fulfilment_state <> 'completed';
