-- The operator list (GET .../productOrder?kind=&fulfilmentState=&createdBefore=) filters on kind and
-- fulfilment_state and sorts by created_at DESC. created_at is already indexed
-- (idx_product_orders_created_at, 000001), so a createdBefore filter is served by it. This adds the
-- two filters the operator uses to find work, each with created_at DESC as its second column so the
-- ORDER BY comes out of the index: kind=termination is the minority of the rows, and
-- fulfilment_state is partial (it is NULL until the first fulfilment event, and 'completed' is the
-- overwhelming majority, so the index would otherwise mostly hold rows nobody asks for).
-- Expand only: an old binary ignores the indexes.
-- Plain CREATE INDEX, not CONCURRENTLY: the file runs in golang-migrate's multi-statement
-- transaction (SET LOCAL needs one), where CONCURRENTLY cannot run. It blocks writes to
-- product_orders for the build, acceptable at this table's size (one row per checkout; the
-- precedent is pocv 000009, MIGRATIONS.md s.3). lock_timeout makes it fail fast instead of queueing.
SET LOCAL lock_timeout = '5s';
CREATE INDEX idx_product_orders_kind_created_at ON product_orders (kind, created_at DESC);
CREATE INDEX idx_product_orders_fulfilment_state_created_at ON product_orders (fulfilment_state, created_at DESC)
    WHERE fulfilment_state IS NOT NULL AND fulfilment_state <> 'completed';
