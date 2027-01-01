SET LOCAL lock_timeout = '5s';

ALTER TABLE resource_order_items DROP CONSTRAINT resource_order_items_cancelled_at_check;
