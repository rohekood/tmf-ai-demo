SET LOCAL lock_timeout = '5s';

-- The country of the customer's postal address (customer-management's contactMediums[].country),
-- the region of the VAT rate table (PRICING_TAX_RATES "category@REGION"). Empty when the customer
-- has no postal address with a country: the category's rate for every region applies. Existing
-- rows get '' until the customer's next evt.customer.created|updated. An older image ignores the
-- column.
ALTER TABLE customer_tiers ADD COLUMN country TEXT NOT NULL DEFAULT '';
