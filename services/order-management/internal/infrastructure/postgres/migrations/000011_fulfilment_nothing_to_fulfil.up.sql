-- The service order of a product order can report that it has nothing to fulfil (Service Ordering: no
-- item needs a resource, so the order stays acknowledged for good; Order Decomposition: no item
-- decomposed into a service item). The flag is that of the latest recorded event: the next state
-- replaces it. A termination does not wait for a final state of such an order (CheckOriginal).
-- Expand only: an old binary ignores the column, every stored order has something to fulfil (false).
-- Locks product_orders (ACCESS EXCLUSIVE): fail fast instead of queueing behind a long transaction.
SET LOCAL lock_timeout = '5s';
ALTER TABLE product_orders
    ADD COLUMN fulfilment_nothing_to_fulfil boolean NOT NULL DEFAULT false;
