DROP INDEX IF EXISTS pool_items_free_idx;
CREATE INDEX pool_items_free_idx ON pool_items (resource_specification_id, seq) WHERE allocated_item_id IS NULL;
ALTER TABLE pool_items DROP COLUMN IF EXISTS retired_at;
