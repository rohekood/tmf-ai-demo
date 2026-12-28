-- Lossy by nature: the credit lines go, and the bills they were on are totalled again from the
-- charge lines that remain (a bill left with no line is deleted).
DELETE FROM bill_lines WHERE type = 'credit';
ALTER TABLE bills DROP CONSTRAINT IF EXISTS bills_prepaid_not_negative;
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_shape;
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_type_check;
ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_type_check CHECK (type IN ('recurring', 'oneTime'));
ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_net_minor_check CHECK (net_minor >= 0);
ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_tax_minor_check CHECK (tax_minor >= 0);
ALTER TABLE bill_lines ADD CONSTRAINT bill_lines_prepaid_within_gross CHECK (prepaid_minor >= 0 AND prepaid_minor <= gross_minor);
ALTER TABLE bill_lines DROP CONSTRAINT IF EXISTS bill_lines_credit_note_key;
ALTER TABLE bill_lines DROP COLUMN IF EXISTS credit_note_id;
ALTER TABLE bill_lines ALTER COLUMN charge_id SET NOT NULL;
DROP TABLE IF EXISTS credit_notes;
DELETE FROM bills b WHERE NOT EXISTS (SELECT 1 FROM bill_lines l WHERE l.bill_id = b.id);
UPDATE bills b SET
    net_minor = (SELECT sum(l.net_minor) FROM bill_lines l WHERE l.bill_id = b.id),
    tax_minor = (SELECT sum(l.tax_minor) FROM bill_lines l WHERE l.bill_id = b.id),
    gross_minor = (SELECT sum(l.gross_minor) FROM bill_lines l WHERE l.bill_id = b.id),
    prepaid_minor = (SELECT sum(l.prepaid_minor) FROM bill_lines l WHERE l.bill_id = b.id);
ALTER TABLE bills ADD CONSTRAINT bills_net_minor_check CHECK (net_minor >= 0);
ALTER TABLE bills ADD CONSTRAINT bills_tax_minor_check CHECK (tax_minor >= 0);
ALTER TABLE bills ADD CONSTRAINT bills_prepaid_within_gross CHECK (prepaid_minor >= 0 AND prepaid_minor <= gross_minor);
ALTER TABLE terminated_items DROP COLUMN IF EXISTS credit_settled_at;
