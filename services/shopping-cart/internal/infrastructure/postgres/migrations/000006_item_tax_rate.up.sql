-- gap-025-rating: the VAT rate Pricing answered for an item's recurring unit price, carried as the
-- taxRate of the recurring itemPrice entry so Rating can add the VAT to the recurring charge.
-- 0 = no VAT (or an item priced before this column existed: it is repriced at the cart's next change).
ALTER TABLE cart_items ADD COLUMN IF NOT EXISTS tax_rate DECIMAL(7, 4) NOT NULL DEFAULT 0;
