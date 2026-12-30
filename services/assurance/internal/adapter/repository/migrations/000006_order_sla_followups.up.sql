-- gap-025-assurance-b2b-order-sla-followups: an order whose customer could not be asked (Customer
-- Management down) is kept as a pending row and retried by the monitor instead of being
-- dead-lettered; an order that ended before its created event is kept as a closed row with no
-- customer (a tombstone) so the created event starts no clock. Same unique order_id as before.
ALTER TABLE order_slas DROP CONSTRAINT order_slas_status_check;
ALTER TABLE order_slas ADD CONSTRAINT order_slas_status_check
    CHECK (status IN ('open', 'pending', 'fulfilled', 'cancelled', 'not_b2b', 'unclassified'));
ALTER TABLE order_slas ADD COLUMN attempts integer NOT NULL DEFAULT 0;
ALTER TABLE order_slas ADD COLUMN next_attempt_at timestamptz;
-- What the monitor scans for pending orders: by their next attempt.
CREATE INDEX order_slas_pending_idx ON order_slas (next_attempt_at) WHERE status = 'pending';
