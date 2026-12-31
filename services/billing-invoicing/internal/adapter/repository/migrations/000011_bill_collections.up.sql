-- Bill collection (real-recurring-bill-collection): every issued bill is charged once through
-- Account Payment with the payment method on file. One row per bill is the state machine of that
-- charge, and the primary key (bill_id) is what makes "once" a database fact: a bill has at most one
-- collection, so no replica, redelivery or restart can start a second.
--
--   pending     issued, to be charged (next_attempt_at says when: a retry waits out its backoff)
--   collecting  claimed by a worker (claimed_until is its lease; a worker that dies mid-charge
--               loses the lease and another claims the row: Account Payment charges once per bill
--               key, so asking again is safe)
--   charged     Account Payment captured the money (payment_id); allocating it to the bill is next
--   collected   charged and allocated: the bill's amount due fell by the payment
--   failed      a definite refusal (a decline, no payment method on file, a closed account) or the
--               retries ran out: failure_reason says which. Recorded on the bill, never retried.
--   notDue      nothing was due when the worker looked (paid, or a credit balance): no charge
--   skipped     a bill made before collection existed: never charged retroactively
--
-- amount_minor is fixed when the first attempt starts and every retry asks for exactly that amount,
-- so a later payment cannot change what an earlier, interrupted attempt asked of the gateway.
CREATE TABLE bill_collections (
    bill_id            uuid PRIMARY KEY REFERENCES bills (id),
    billing_account_id text NOT NULL,
    state              text NOT NULL CHECK (state IN ('pending', 'collecting', 'charged', 'collected', 'failed', 'notDue', 'skipped')),
    amount_minor       bigint CHECK (amount_minor > 0),
    currency           text,
    attempts           integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at    timestamptz NOT NULL,
    claimed_until      timestamptz,
    payment_id         uuid,
    failure_reason     text NOT NULL DEFAULT '',
    last_error         text NOT NULL DEFAULT '',
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT bill_collections_charged_chk CHECK (state NOT IN ('charged', 'collected') OR (payment_id IS NOT NULL AND amount_minor IS NOT NULL)),
    CONSTRAINT bill_collections_failed_chk CHECK (state <> 'failed' OR failure_reason <> '')
);
-- The worker's scan: what is due, and what a dead worker left claimed.
CREATE INDEX bill_collections_due_idx ON bill_collections (next_attempt_at) WHERE state IN ('pending', 'collecting', 'charged');
CREATE INDEX bill_collections_account_idx ON bill_collections (billing_account_id);

-- The bills that exist now were made before collection: they are not charged after the fact.
INSERT INTO bill_collections (bill_id, billing_account_id, state, next_attempt_at, failure_reason)
SELECT id, billing_account_id, 'skipped', now(), 'predatesCollection' FROM bills;

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON bill_collections
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
