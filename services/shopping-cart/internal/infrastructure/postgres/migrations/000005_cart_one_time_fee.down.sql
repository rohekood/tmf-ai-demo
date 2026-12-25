ALTER TABLE cart_items DROP COLUMN IF EXISTS one_time_tax_amount;
ALTER TABLE cart_items DROP COLUMN IF EXISTS one_time_net_amount;
ALTER TABLE cart_items DROP COLUMN IF EXISTS one_time_tax_rate;
ALTER TABLE cart_items DROP COLUMN IF EXISTS one_time_unit_amount;
ALTER TABLE carts DROP COLUMN IF EXISTS one_time_tax_rate;
ALTER TABLE carts DROP COLUMN IF EXISTS total_one_time_tax_amount;
ALTER TABLE carts DROP COLUMN IF EXISTS total_one_time_net_amount;
ALTER TABLE carts DROP COLUMN IF EXISTS total_one_time_amount;
