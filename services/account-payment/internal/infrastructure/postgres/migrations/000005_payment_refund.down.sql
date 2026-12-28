-- A refunded payment has no place in the old status set: it is a done one again (the refund
-- itself stays at the provider).
UPDATE payments SET status = 'done' WHERE status = 'refunded';
ALTER TABLE payments DROP CONSTRAINT payments_status_check;
ALTER TABLE payments ADD CONSTRAINT payments_status_check CHECK (status IN ('done', 'declined', 'voided'));
ALTER TABLE payments DROP COLUMN refund_reference;
ALTER TABLE payments DROP COLUMN refunded_at;
