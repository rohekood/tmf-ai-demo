-- The one-time fee total (an install fee) next to the recurring totals, as the cart published it in
-- cartTotalPrice[] with priceType oneTime: {net, tax, gross, taxRate} in the row's currency. NULL
-- when the cart has no fee. The per-item fee lives in the items JSON (items[].oneTime).
ALTER TABLE priced_carts ADD COLUMN one_time JSONB;
ALTER TABLE quotes ADD COLUMN one_time JSONB;
