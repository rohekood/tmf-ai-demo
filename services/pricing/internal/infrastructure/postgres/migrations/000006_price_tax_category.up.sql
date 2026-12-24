-- The tax category of an offering's price (TMF620 ProductOfferingPrice.tax[].taxCategory), as the
-- catalog's offering events carry it. Empty means the catalog names none: the offering is taxed
-- at the default rate (PRICING_VAT_RATE). Existing rows get '' until the next offering event.
ALTER TABLE price_lookup ADD COLUMN tax_category TEXT NOT NULL DEFAULT '';
