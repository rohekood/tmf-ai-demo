-- terminated_service_items remembers every service item whose termination was seen: a service order
-- of delete items completed (evt.service.order.state.changed), each naming the item of the service
-- order of the product order that created the service. One row per (product order, item).
-- The termination and the creation of the service travel on the same queue but may be handled in
-- either order, so a service created after its termination is created terminated.
CREATE TABLE terminated_service_items (
    product_order_id VARCHAR(255) NOT NULL,
    service_order_item_id VARCHAR(255) NOT NULL,
    terminated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (product_order_id, service_order_item_id)
);

CREATE TRIGGER audit_trigger_terminated_service_items AFTER INSERT OR UPDATE OR DELETE ON terminated_service_items FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
