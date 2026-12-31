-- Locks product_orders (ACCESS EXCLUSIVE): fail fast instead of queueing behind a long transaction.
SET LOCAL lock_timeout = '5s';
ALTER TABLE product_orders
    DROP COLUMN IF EXISTS fulfilment_nothing_to_fulfil;
