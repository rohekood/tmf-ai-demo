-- The part of a bill (and of each line) that checkout already collected. Checkout charges the first
-- period's recurring gross before the order exists, and Rating's one recurring charge per order item
-- is that same first period, so a recurring line is prepaid in full; the one-time fee is not. The
-- bill asks for the gross less this amount (amountDue = gross_minor - prepaid_minor).
ALTER TABLE bill_lines ADD COLUMN prepaid_minor bigint NOT NULL DEFAULT 0;
ALTER TABLE bills ADD COLUMN prepaid_minor bigint NOT NULL DEFAULT 0;

-- Bills made before this migration billed the recurring lines again in full: mark them as prepaid.
UPDATE bill_lines SET prepaid_minor = gross_minor WHERE type = 'recurring';
UPDATE bills b SET prepaid_minor = COALESCE((SELECT sum(l.prepaid_minor) FROM bill_lines l WHERE l.bill_id = b.id), 0);

ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_prepaid_within_gross CHECK (prepaid_minor >= 0 AND prepaid_minor <= gross_minor);
ALTER TABLE bills ADD CONSTRAINT bills_prepaid_within_gross CHECK (prepaid_minor >= 0 AND prepaid_minor <= gross_minor);
