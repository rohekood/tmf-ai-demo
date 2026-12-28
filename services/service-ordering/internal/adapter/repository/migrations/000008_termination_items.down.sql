ALTER TABLE service_order_items DROP CONSTRAINT service_order_items_terminates_check;
ALTER TABLE service_order_items DROP CONSTRAINT service_order_items_action_check;
-- A delete item cannot be represented before this migration: delete the orders that hold one.
DELETE FROM activation_requests WHERE service_order_id IN (SELECT service_order_id FROM service_order_items WHERE action = 'delete');
DELETE FROM service_order_items WHERE service_order_id IN (SELECT service_order_id FROM service_order_items WHERE action = 'delete');
DELETE FROM service_orders WHERE id NOT IN (SELECT service_order_id FROM service_order_items);
ALTER TABLE service_order_items ADD CONSTRAINT service_order_items_action_check CHECK (action IN ('add'));
ALTER TABLE service_order_items
    DROP COLUMN terminates_item_id,
    DROP COLUMN terminates_order_id;
