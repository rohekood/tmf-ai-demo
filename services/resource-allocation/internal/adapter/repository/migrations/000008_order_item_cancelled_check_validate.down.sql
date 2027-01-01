-- The validation cannot be undone in place: the constraint is dropped and added again NOT VALID,
-- which is what 000007 left. The dates backfilled by the up file stay (no data is lost).
SET LOCAL lock_timeout = '5s';

ALTER TABLE resource_order_items DROP CONSTRAINT resource_order_items_cancelled_at_check;
ALTER TABLE resource_order_items
    ADD CONSTRAINT resource_order_items_cancelled_at_check
    CHECK ((state = 'cancelled') = (cancelled_at IS NOT NULL)) NOT VALID;
