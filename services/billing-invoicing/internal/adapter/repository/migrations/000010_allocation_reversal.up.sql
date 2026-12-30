-- Payment reversal (gap-025-invoicing-payment-reversal): a later payment that Account Payment voided
-- or refunded afterwards is taken off the bill again. The allocation row stays (the payment is
-- allocated once, ever: the unique index keeps a reversed payment from being allocated again) and
-- records when and why it was reversed; the bill's paid_minor and state are moved in the same
-- transaction, and the audit trigger records who did it.
ALTER TABLE payment_allocations
    ADD COLUMN reversed_at     timestamptz,
    ADD COLUMN reversed_status text,
    ADD CONSTRAINT payment_allocations_reversal_chk CHECK (
        (reversed_at IS NULL AND reversed_status IS NULL)
        OR (reversed_at IS NOT NULL AND kind = 'bill' AND reversed_status IN ('voided', 'refunded')));
