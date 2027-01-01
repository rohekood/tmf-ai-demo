-- cart-order-price-alteration: the priceAlteration list (TMF622/TMF663) of an item's recurring unit
-- price, built from the discounts Pricing lists in cmd.cart.price.update: a JSON array of
-- {name, priceType, price: {dutyFreeAmount: {unit, value}}}. NULL = none (an item priced before
-- this column existed, or without a discount). Additive: the previous image ignores the column.
SET LOCAL lock_timeout = '5s';
ALTER TABLE cart_items ADD COLUMN IF NOT EXISTS price_alterations JSONB;
