-- The delete action: one item of a completed order can give its resource back while the order's
-- other items keep theirs (docs/ARCHITECTURE.md section 4). An item that is cancelled records
-- when and why, like the order does. Expand step (docs/architecture/MIGRATIONS.md s.3): nullable
-- column and a column with a constant default, which the previous release neither reads nor
-- writes, so old and new pods can share the schema during a rolling deploy.
SET LOCAL lock_timeout = '5s';

ALTER TABLE resource_order_items
    ADD COLUMN cancelled_at         timestamptz,
    ADD COLUMN cancellation_reason  text NOT NULL DEFAULT '';

-- Precheck: an item can only be cancelled together with its order until now, so an item is
-- cancelled only in a cancelled order. Anything else is data this migration cannot explain, and
-- the backfill below would give it a date it never had: stop and let an operator look.
DO $$
DECLARE
    n bigint;
BEGIN
    SELECT count(*) INTO n
    FROM resource_order_items i JOIN resource_orders o ON o.id = i.resource_order_id
    WHERE i.state = 'cancelled' AND o.state <> 'cancelled';
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 000006: % cancelled order item(s) belong to an order that is not cancelled', n;
    END IF;
END
$$;

-- Backfill: the items that were cancelled with their order were cancelled when it was.
UPDATE resource_order_items i
SET cancelled_at = COALESCE(o.cancelled_at, o.updated_at),
    cancellation_reason = o.cancellation_reason
FROM resource_orders o
WHERE o.id = i.resource_order_id AND i.state = 'cancelled';

-- Not added here: CHECK ((state = 'cancelled') = (cancelled_at IS NOT NULL)). A previous-release pod
-- still cancels items without a date, so the constraint is the contract step of a later release
-- (followup recorded on gap-025-resource-allocation-delete-action).
