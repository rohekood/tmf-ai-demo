-- The product orders whose cancel arrived before their service order existed (the cancel overtook
-- cmd.service.order.create): the later create honours it by cancelling the order it stores
-- (docs: services/service-ordering/docs/ARCHITECTURE.md, "Product order cancel"). One row per
-- external id (the product order id); a row is only ever added.
CREATE TABLE cancelled_product_orders (
    external_id  text PRIMARY KEY,
    cancelled_at timestamptz NOT NULL DEFAULT now()
);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON cancelled_product_orders
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
