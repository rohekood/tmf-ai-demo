-- LOSSY: drops the stored priceAlteration lists; the next cmd.cart.price.update restores them.
SET LOCAL lock_timeout = '5s';
ALTER TABLE cart_items DROP COLUMN IF EXISTS price_alterations;
