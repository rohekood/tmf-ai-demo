ALTER TABLE product_orders
    DROP CONSTRAINT IF EXISTS product_orders_installation_all_or_none,
    DROP COLUMN IF EXISTS installation_completed_at,
    DROP COLUMN IF EXISTS installation_work_order_id;
