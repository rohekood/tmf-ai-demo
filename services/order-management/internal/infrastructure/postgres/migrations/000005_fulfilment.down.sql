ALTER TABLE product_orders
    DROP CONSTRAINT IF EXISTS product_orders_fulfilment_state_valid,
    DROP CONSTRAINT IF EXISTS product_orders_fulfilment_all_or_none,
    DROP COLUMN IF EXISTS fulfilment_at,
    DROP COLUMN IF EXISTS fulfilment_reason,
    DROP COLUMN IF EXISTS fulfilment_state,
    DROP COLUMN IF EXISTS fulfilment_service_order_id;
