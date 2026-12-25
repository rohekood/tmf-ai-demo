-- A captured payment can be voided (the saga that took it was compensated): status voided and the
-- time it happened.
ALTER TABLE payments DROP CONSTRAINT payments_status_check;
ALTER TABLE payments ADD CONSTRAINT payments_status_check CHECK (status IN ('done', 'declined', 'voided'));
ALTER TABLE payments ADD COLUMN voided_at TIMESTAMP NULL;

-- A void names the saga id, which is the idempotency key of the capture, not the billing account:
-- find the payment of a key whatever its account.
CREATE INDEX idx_payments_idempotency_key ON payments(idempotency_key);

-- payment_voids remembers every key a void was received for, also when no payment existed yet: a
-- capture for that key that arrives afterwards (the void overtook it) is declined instead of
-- capturing money for a saga that already gave up.
CREATE TABLE payment_voids (
    idempotency_key VARCHAR(255) PRIMARY KEY,
    reason VARCHAR(255) NOT NULL DEFAULT '',
    voided_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TRIGGER audit_trigger_payment_voids AFTER INSERT OR UPDATE OR DELETE ON payment_voids FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
