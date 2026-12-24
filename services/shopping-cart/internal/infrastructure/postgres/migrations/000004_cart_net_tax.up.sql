-- GAP-023: with the Pricing service the cart's total_price_amount is the GROSS (net + VAT) the
-- customer pays; these columns keep what explains it. Additive and backward compatible: carts
-- written before this migration, and carts priced by the cart itself (no Pricing service), have no
-- tax, so their net is the total and tax and rate are 0.
ALTER TABLE carts ADD COLUMN IF NOT EXISTS total_net_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
ALTER TABLE carts ADD COLUMN IF NOT EXISTS total_tax_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
ALTER TABLE carts ADD COLUMN IF NOT EXISTS tax_rate DECIMAL(7, 4) NOT NULL DEFAULT 0;
UPDATE carts SET total_net_amount = COALESCE(total_price_amount, 0);
