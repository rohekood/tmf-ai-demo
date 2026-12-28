-- Lossy: the record of which bill took over which credit balance goes.
DROP INDEX IF EXISTS bills_carried_to_idx;
ALTER TABLE bills DROP CONSTRAINT IF EXISTS bills_carried_to_other;
ALTER TABLE bills DROP COLUMN IF EXISTS carried_to_bill_id;
ALTER TABLE bills DROP COLUMN IF EXISTS carried_credit_minor;
