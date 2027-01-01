-- Customer consent to recurring charges (real-bill-collection-consent): the proof that a customer
-- agreed that a payment method may be charged automatically, without their presence, for the bills
-- issued while the agreement stands (the mandate of a merchant-initiated transaction, PSD2/SCA).
-- Bill collection charges nothing without a row here that names the method on file, was given at or
-- before the bill was issued and is not withdrawn.
--
-- A row is never updated except to withdraw it (withdrawn_at) and never deleted except with its
-- anonymised billing account by the retention job. given_at is the server's clock, so a consent
-- cannot be backdated. text_version is the id of the text the customer saw (the wording is not kept
-- here). payment_method_ref is the provider token: a customer's erasure replaces it, like a payment's.
-- Expand step: a new table, the previous release's code does not know it.
SET LOCAL lock_timeout = '5s';
CREATE TABLE recurring_payment_consents (
    id                 UUID PRIMARY KEY,
    account_id         UUID NOT NULL REFERENCES billing_accounts (id) ON DELETE CASCADE,
    payment_method_ref TEXT NOT NULL,
    text_version       TEXT NOT NULL,
    channel            TEXT NOT NULL CHECK (channel IN ('web', 'mobile', 'agent')),
    order_id           TEXT NOT NULL DEFAULT '',
    given_at           TIMESTAMPTZ NOT NULL,
    withdrawn_at       TIMESTAMPTZ NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- One standing agreement per method, text version and order: a repeat of a record is the same consent.
CREATE UNIQUE INDEX idx_consents_standing ON recurring_payment_consents (account_id, payment_method_ref, text_version, order_id)
    WHERE withdrawn_at IS NULL;
CREATE INDEX idx_consents_account_method ON recurring_payment_consents (account_id, payment_method_ref);
CREATE TRIGGER audit_trigger_recurring_payment_consents AFTER INSERT OR UPDATE OR DELETE ON recurring_payment_consents
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
