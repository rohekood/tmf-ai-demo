-- LOSSY: drops the replicated countries; carts are taxed at the region-less rates until each
-- customer's next evt.customer.created|updated brings the column's data back after a re-apply.
SET LOCAL lock_timeout = '5s';

ALTER TABLE customer_tiers DROP COLUMN IF EXISTS country;
