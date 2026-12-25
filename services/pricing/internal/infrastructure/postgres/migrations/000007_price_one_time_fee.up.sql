-- The one-time (install) fee of an offering that also has a recurring price, as the catalog's
-- offering events carry it (the first one_time price next to the recurring winner). It has its
-- own currency and tax category: VAT on the fee follows the fee price's category. NULL
-- one_time_amount means the offering has no fee. Existing rows have none until the next
-- offering event; the fee is written and ordered with the rest of the row (source_updated_at).
ALTER TABLE price_lookup
    ADD COLUMN one_time_amount NUMERIC(10, 2),
    ADD COLUMN one_time_currency CHAR(3),
    ADD COLUMN one_time_tax_category TEXT NOT NULL DEFAULT '';
