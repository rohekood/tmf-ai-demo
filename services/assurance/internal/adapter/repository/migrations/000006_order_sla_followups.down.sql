DROP INDEX IF EXISTS order_slas_pending_idx;
ALTER TABLE order_slas DROP COLUMN IF EXISTS next_attempt_at;
ALTER TABLE order_slas DROP COLUMN IF EXISTS attempts;
-- Rows the 000006 statuses created cannot satisfy the old constraint.
DELETE FROM order_slas WHERE status IN ('pending', 'not_b2b', 'unclassified') OR customer_id = '';
ALTER TABLE order_slas DROP CONSTRAINT order_slas_status_check;
ALTER TABLE order_slas ADD CONSTRAINT order_slas_status_check CHECK (status IN ('open', 'fulfilled', 'cancelled'));
