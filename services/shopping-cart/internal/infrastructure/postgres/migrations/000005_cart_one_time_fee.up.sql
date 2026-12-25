-- gap-008: the one-time fee (an install fee) Pricing answers next to the recurring price. A
-- separate price, never part of total_price_amount (the recurring gross) or unit_amount; 0 means
-- no fee. Additive and backward compatible: existing carts have no fee.
ALTER TABLE carts ADD COLUMN IF NOT EXISTS total_one_time_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
ALTER TABLE carts ADD COLUMN IF NOT EXISTS total_one_time_net_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
ALTER TABLE carts ADD COLUMN IF NOT EXISTS total_one_time_tax_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
ALTER TABLE carts ADD COLUMN IF NOT EXISTS one_time_tax_rate DECIMAL(7, 4) NOT NULL DEFAULT 0;
ALTER TABLE cart_items ADD COLUMN IF NOT EXISTS one_time_unit_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
ALTER TABLE cart_items ADD COLUMN IF NOT EXISTS one_time_tax_rate DECIMAL(7, 4) NOT NULL DEFAULT 0;
ALTER TABLE cart_items ADD COLUMN IF NOT EXISTS one_time_net_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
ALTER TABLE cart_items ADD COLUMN IF NOT EXISTS one_time_tax_amount DECIMAL(10, 2) NOT NULL DEFAULT 0;
