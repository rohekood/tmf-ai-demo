-- A captured payment whose order was cancelled is refunded: status refunded, when, and the
-- gateway's reference of the refund (empty until then).
ALTER TABLE payments DROP CONSTRAINT payments_status_check;
ALTER TABLE payments ADD CONSTRAINT payments_status_check CHECK (status IN ('done', 'declined', 'voided', 'refunded'));
ALTER TABLE payments ADD COLUMN refunded_at TIMESTAMP NULL;
ALTER TABLE payments ADD COLUMN refund_reference VARCHAR(255) NOT NULL DEFAULT '';
