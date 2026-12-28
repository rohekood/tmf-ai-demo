DROP TABLE IF EXISTS product_terminations;
ALTER TABLE product_orders DROP CONSTRAINT IF EXISTS product_orders_kind_check, DROP COLUMN IF EXISTS kind;
