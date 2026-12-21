-- Drops the recorded order ids; the orders themselves live in Order Management.
ALTER TABLE saga_instances DROP COLUMN IF EXISTS order_id;
