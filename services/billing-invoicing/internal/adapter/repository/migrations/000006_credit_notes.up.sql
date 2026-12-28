-- The pro-rata credit of a product ended part-way through a paid period (owner decision 2026-12-28):
-- a credit note for the unused days, applied on the next bill as a negative line.
--
-- One credit note per credited charge (credit_notes_charge_key): that is what makes the credit of a
-- termination happen once however often its event is redelivered or a bill run settles it. The
-- amounts are the credited amounts (positive); the bill line that applies the note is negative.
CREATE TABLE credit_notes (
    id                   uuid PRIMARY KEY,
    billing_account_id   text NOT NULL,
    -- Rating's id of the credited charge: the link to the original invoice line (bill_lines.charge_id).
    charge_id            uuid NOT NULL,
    order_id             text NOT NULL DEFAULT '',
    item_id              text NOT NULL DEFAULT '',
    offering_id          text NOT NULL DEFAULT '',
    termination_order_id text NOT NULL,
    description          text NOT NULL DEFAULT '',
    currency             char(3) NOT NULL,
    terminated_at        timestamptz NOT NULL,
    period_start         timestamptz NOT NULL,
    period_end           timestamptz NOT NULL,
    days_in_period       integer NOT NULL CHECK (days_in_period > 0),
    unused_days          integer NOT NULL CHECK (unused_days > 0),
    -- The VAT rate of the credited charge, never today's catalog rate.
    tax_rate             numeric(5,4) NOT NULL CHECK (tax_rate >= 0 AND tax_rate <= 1),
    net_minor            bigint NOT NULL CHECK (net_minor >= 0),
    tax_minor            bigint NOT NULL CHECK (tax_minor >= 0),
    gross_minor          bigint NOT NULL CHECK (gross_minor > 0),
    charge_gross_minor   bigint NOT NULL CHECK (charge_gross_minor >= gross_minor),
    state                text NOT NULL DEFAULT 'issued' CHECK (state IN ('issued', 'applied')),
    applied_bill_id      uuid REFERENCES bills (id),
    issued_at            timestamptz NOT NULL,
    CONSTRAINT credit_notes_gross_is_net_plus_tax CHECK (gross_minor = net_minor + tax_minor),
    CONSTRAINT credit_notes_unused_within_period CHECK (unused_days <= days_in_period),
    CONSTRAINT credit_notes_applied_has_a_bill CHECK ((state = 'applied') = (applied_bill_id IS NOT NULL)),
    CONSTRAINT credit_notes_charge_key UNIQUE (charge_id)
);
CREATE INDEX credit_notes_account_idx ON credit_notes (billing_account_id, issued_at DESC);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON credit_notes
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

-- Whether the credit of an ended item was decided (a note made, or nothing to credit). A termination
-- whose charge Rating has not booked yet stays unsettled and the next bill run tries again. Items
-- ended before this migration are unsettled: the next run credits what is still unused.
ALTER TABLE terminated_items ADD COLUMN credit_settled_at timestamptz NULL;

-- A bill line is a charge or a credit. A credit line has no charge, applies one credit note and is
-- negative; the bill's totals can then be negative too (a credit balance).
ALTER TABLE bill_lines ALTER COLUMN charge_id DROP NOT NULL;
ALTER TABLE bill_lines ADD COLUMN credit_note_id uuid NULL REFERENCES credit_notes (id);
ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_credit_note_key UNIQUE (credit_note_id);
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_type_check;
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_net_minor_check;
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_tax_minor_check;
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_prepaid_within_gross;
ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_type_check CHECK (type IN ('recurring', 'oneTime', 'credit'));
ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_shape CHECK (
    (type = 'credit' AND credit_note_id IS NOT NULL AND charge_id IS NULL
        AND net_minor <= 0 AND tax_minor <= 0 AND gross_minor < 0 AND prepaid_minor = 0)
    OR
    (type <> 'credit' AND credit_note_id IS NULL AND charge_id IS NOT NULL
        AND net_minor >= 0 AND tax_minor >= 0 AND prepaid_minor >= 0 AND prepaid_minor <= gross_minor));
ALTER TABLE bills DROP CONSTRAINT IF EXISTS bills_net_minor_check;
ALTER TABLE bills DROP CONSTRAINT IF EXISTS bills_tax_minor_check;
ALTER TABLE bills DROP CONSTRAINT IF EXISTS bills_prepaid_within_gross;
-- Prepaid can exceed the gross of a bill whose credit lines outweigh what it charged: the customer
-- then has paid more than the bill asks (a negative amount due).
ALTER TABLE bills ADD CONSTRAINT bills_prepaid_not_negative CHECK (prepaid_minor >= 0);
