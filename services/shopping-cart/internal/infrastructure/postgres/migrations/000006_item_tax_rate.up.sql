-- gap-025-rating: the VAT rate Pricing answered for an item's recurring unit price, carried as the
-- taxRate of the recurring itemPrice entry so Rating can add the VAT to the recurring charge.
-- NULL = unknown (an item priced before this column existed, repriced at the cart's next change, or a
-- Pricing message without taxRate); 0 is a real 0% rate. No default, so the two are never confused.
ALTER TABLE cart_items ADD COLUMN IF NOT EXISTS tax_rate DECIMAL(7, 4);
