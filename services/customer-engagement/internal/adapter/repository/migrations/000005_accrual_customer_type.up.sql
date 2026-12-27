-- The customer type (B2C earns on the gross amount, B2B on the net) that decided an accrual's
-- basis. Accruals of before the type was read stay NULL: they were earned on the net amount.
ALTER TABLE loyalty_accruals ADD COLUMN customer_type text CHECK (customer_type IN ('B2C', 'B2B'));
