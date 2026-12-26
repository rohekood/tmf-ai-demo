-- cancelled_product_orders remembers every product order whose cancel was seen
-- (evt.order.management.cancelled, result cancelled or already_cancelled), one row per order id.
-- The cancel and the service order's completed event travel on different queues and may arrive in
-- either order: a service created after its product order's cancel is created terminated.
CREATE TABLE cancelled_product_orders (
    product_order_id VARCHAR(255) PRIMARY KEY,
    cancelled_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TRIGGER audit_trigger_cancelled_product_orders AFTER INSERT OR UPDATE OR DELETE ON cancelled_product_orders FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();

-- Terminating by product order is the hot path of the cancel event.
CREATE INDEX idx_services_product_order ON services(product_order_id);
