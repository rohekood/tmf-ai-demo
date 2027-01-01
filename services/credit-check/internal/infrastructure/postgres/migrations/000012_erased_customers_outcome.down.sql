ALTER TABLE erased_customers DROP CONSTRAINT IF EXISTS erased_customers_outcome_check;
ALTER TABLE erased_customers DROP COLUMN IF EXISTS outcome;
