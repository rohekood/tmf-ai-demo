ALTER TABLE customer_tiers DROP COLUMN IF EXISTS source_updated_at;
ALTER TABLE price_lookup DROP COLUMN IF EXISTS active;
ALTER TABLE price_lookup DROP COLUMN IF EXISTS source_updated_at;
