ALTER TABLE bills DROP CONSTRAINT IF EXISTS bills_prepaid_within_gross;
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_prepaid_within_gross;
ALTER TABLE bills DROP COLUMN IF EXISTS prepaid_minor;
ALTER TABLE bill_lines DROP COLUMN IF EXISTS prepaid_minor;
