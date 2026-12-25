DROP TABLE payment_voids;
DROP INDEX idx_payments_idempotency_key;
ALTER TABLE payments DROP COLUMN voided_at;
-- A voided payment has no place in the old status set: it is a done one again.
UPDATE payments SET status = 'done' WHERE status = 'voided';
ALTER TABLE payments DROP CONSTRAINT payments_status_check;
ALTER TABLE payments ADD CONSTRAINT payments_status_check CHECK (status IN ('done', 'declined'));
