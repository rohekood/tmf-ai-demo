ALTER TABLE IF EXISTS pool_items DROP CONSTRAINT IF EXISTS pool_items_allocated_item_fkey;
DROP TABLE IF EXISTS resource_order_items;
DROP TABLE IF EXISTS pool_items;
DROP TABLE IF EXISTS resource_orders;
DROP TABLE IF EXISTS resource_specifications;
