-- Validates the constraint 000007 added NOT VALID (VALIDATE takes SHARE UPDATE EXCLUSIVE: reads and
-- writes go on). Rows stored between 000006 and 000007 by a pod of the previous release may be
-- cancelled without a date: give them the date their order was cancelled, as 000006 did, so the
-- validation does not fail the start of every replica.
SET LOCAL lock_timeout = '5s';

UPDATE resource_order_items i
SET cancelled_at = COALESCE(o.cancelled_at, o.updated_at)
FROM resource_orders o
WHERE o.id = i.resource_order_id AND i.state = 'cancelled' AND i.cancelled_at IS NULL;

ALTER TABLE resource_order_items VALIDATE CONSTRAINT resource_order_items_cancelled_at_check;
