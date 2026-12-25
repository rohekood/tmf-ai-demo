ALTER TABLE price_lookup
    DROP COLUMN IF EXISTS one_time_amount,
    DROP COLUMN IF EXISTS one_time_currency,
    DROP COLUMN IF EXISTS one_time_tax_category;
