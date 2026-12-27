ALTER TABLE resource_order_items
    DROP CONSTRAINT resource_order_items_resource_check,
    DROP COLUMN resource_ref,
    DROP COLUMN resource_value;
