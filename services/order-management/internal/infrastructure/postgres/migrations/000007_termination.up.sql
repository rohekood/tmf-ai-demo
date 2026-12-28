-- Termination orders (TMF622 items with action delete): the order's kind, and one row per product a
-- termination order ends. product_id is the primary key, so a product is ended by at most one
-- order: two concurrent requests cannot both be accepted, and a product that is terminated cannot be
-- terminated again.
ALTER TABLE product_orders
    ADD COLUMN kind varchar(20) NOT NULL DEFAULT 'purchase'
        CONSTRAINT product_orders_kind_check CHECK (kind IN ('purchase', 'termination'));

CREATE TABLE product_terminations (
    product_id uuid PRIMARY KEY,
    order_id uuid NOT NULL REFERENCES product_orders (id),
    created_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX idx_product_terminations_order ON product_terminations (order_id);

CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON product_terminations
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
