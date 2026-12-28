-- A service order of delete items takes down the services a product was sold with: each delete item
-- names the item of the service order of the product order that sold it (docs: services/service-ordering/docs/ARCHITECTURE.md,
-- "Termination").
ALTER TABLE service_order_items
    ADD COLUMN terminates_order_id text NOT NULL DEFAULT '',
    ADD COLUMN terminates_item_id  text NOT NULL DEFAULT '';

ALTER TABLE service_order_items DROP CONSTRAINT service_order_items_action_check;
ALTER TABLE service_order_items ADD CONSTRAINT service_order_items_action_check CHECK (action IN ('add', 'delete'));
-- Only a delete item terminates another item, and it always names it.
ALTER TABLE service_order_items ADD CONSTRAINT service_order_items_terminates_check CHECK (
    (action = 'delete') = (terminates_order_id <> '' AND terminates_item_id <> ''));
