-- Payment allocation (gap-025-invoicing-payment-allocation): the link between a bill and the
-- money that paid it, instead of a rule by charge type.
--
-- order_sagas: which checkout saga paid for an order (from evt.order.management.completed). Rating's
-- charges name the order, Account Payment's checkout payment names the saga (its idempotency key),
-- and this is the only place the two meet. One row per order: the first saga stands.
CREATE TABLE order_sagas (
    order_id           text PRIMARY KEY,
    billing_account_id text NOT NULL,
    saga_id            text NOT NULL,
    recorded_at        timestamptz NOT NULL DEFAULT now()
);

-- payment_allocations: a payment of Account Payment applied to a bill, with the amount it takes off
-- the bill's amount due. kind 'checkout' is the payment of an order's first period, applied to the
-- bill of that order's recurring lines (rounding_minor is the cent difference between the payment
-- and the lines' gross when within rounding, see domain.CheckoutPayments); kind 'bill' is a later
-- payment that named its bill, applied whole. A later payment is allocated once, however often it
-- is read (the unique index); a checkout payment once per bill.
CREATE TABLE payment_allocations (
    payment_id         uuid NOT NULL,
    bill_id            uuid NOT NULL REFERENCES bills (id),
    billing_account_id text NOT NULL,
    kind               text NOT NULL CHECK (kind IN ('checkout', 'bill')),
    order_id           text NOT NULL DEFAULT '',
    amount_minor       bigint NOT NULL CHECK (amount_minor > 0),
    rounding_minor     bigint NOT NULL DEFAULT 0,
    allocated_at       timestamptz NOT NULL,
    PRIMARY KEY (payment_id, bill_id)
);
CREATE UNIQUE INDEX payment_allocations_later_key ON payment_allocations (payment_id) WHERE kind = 'bill';
CREATE INDEX payment_allocations_bill_idx ON payment_allocations (bill_id);

-- What later payments paid of a bill (the sum of its 'bill' allocations): amount due is
-- gross - prepaid (checkout) - paid - carried credit.
ALTER TABLE bills ADD COLUMN paid_minor bigint NOT NULL DEFAULT 0 CHECK (paid_minor >= 0);

-- Bills made before this migration were prepaid by rule (every recurring line), not by a payment:
-- they have no allocation. Their prepaid amounts stand as they were issued.

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON order_sagas
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON payment_allocations
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
