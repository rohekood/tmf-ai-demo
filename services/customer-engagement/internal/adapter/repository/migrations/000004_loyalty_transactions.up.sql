-- The points ledger (TMF658 loyaltyTransaction). Points are signed: an accrual adds, a reversal,
-- a redemption and an expiry take away, so the account balance is the sum of its customer's
-- transactions. An accrual is also a lot: `remaining` is what of it is still unspent, which is
-- what a reversal takes back, a redemption spends (soonest-expiring lot first) and an expiry
-- forfeits once expires_at has passed.
--
-- Unique keys are the idempotency: one transaction of a type per order (accrual, reversal,
-- expiry) and one redemption per customer and reference. NULLs are distinct, so a redemption
-- (no order) and an accrual (no reference) are not constrained by the other's key.
CREATE TABLE loyalty_transactions (
    id          uuid PRIMARY KEY,
    seq         bigint GENERATED ALWAYS AS IDENTITY,
    customer_id text NOT NULL,
    type        text NOT NULL CHECK (type IN ('accrual', 'reversal', 'redemption', 'expiry')),
    points      bigint NOT NULL,
    remaining   bigint NOT NULL DEFAULT 0 CHECK (remaining >= 0),
    order_id    uuid,
    reference   text,
    expires_at  timestamptz,
    created_at  timestamptz NOT NULL,
    CONSTRAINT loyalty_transactions_sign CHECK ((type = 'accrual' AND points >= 0) OR (type <> 'accrual' AND points <= 0)),
    CONSTRAINT loyalty_transactions_lot CHECK (type = 'accrual' OR remaining = 0),
    CONSTRAINT loyalty_transactions_order_type_key UNIQUE (order_id, type),
    CONSTRAINT loyalty_transactions_reference_key UNIQUE (customer_id, reference)
);
CREATE INDEX loyalty_transactions_customer_idx ON loyalty_transactions (customer_id, created_at DESC, seq DESC);
CREATE INDEX loyalty_transactions_lots_idx ON loyalty_transactions (customer_id, expires_at NULLS LAST, created_at) WHERE remaining > 0;
CREATE INDEX loyalty_transactions_due_idx ON loyalty_transactions (expires_at) WHERE remaining > 0 AND expires_at IS NOT NULL;

-- The accruals of before the ledger become its first entries (same ids, never expiring).
INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, order_id, created_at)
SELECT id, customer_id, 'accrual', points, points, order_id, created_at FROM loyalty_accruals ORDER BY created_at, id;

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON loyalty_transactions
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
