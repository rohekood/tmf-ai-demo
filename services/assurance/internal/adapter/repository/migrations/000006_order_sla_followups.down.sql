DROP INDEX IF EXISTS order_slas_pending_idx;
ALTER TABLE order_slas DROP COLUMN IF EXISTS next_attempt_at;
ALTER TABLE order_slas DROP COLUMN IF EXISTS attempts;
-- Delete only what the old schema cannot hold or never wrote: the rows of the new statuses (they
-- would violate the old constraint) and the tombstones of an order that ended before it was seen
-- placed (no customer, and closed at the very instant it was placed: NewOrderTombstone sets both to
-- the same time). A pending row closed by an end event also has no customer id now, but it was
-- placed before it was closed, so it stays: the old schema accepts its fulfilled/cancelled status.
DELETE FROM order_slas
WHERE status IN ('pending', 'not_b2b', 'unclassified')
   OR (customer_id = '' AND closed_at = placed_at);
ALTER TABLE order_slas DROP CONSTRAINT order_slas_status_check;
ALTER TABLE order_slas ADD CONSTRAINT order_slas_status_check CHECK (status IN ('open', 'fulfilled', 'cancelled'));
