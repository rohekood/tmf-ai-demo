-- The customer bill (Billing and Invoicing, TMF678) a payment pays: the payment item of a TMF676
-- payment. NULL for a payment that names none, such as the checkout payment, which Billing links
-- through its saga id. Billing and Invoicing does the allocating; this only stores the reference.
ALTER TABLE payments ADD COLUMN bill_id UUID NULL;
CREATE INDEX idx_payments_bill ON payments (bill_id) WHERE bill_id IS NOT NULL;
