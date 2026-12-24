-- products holds the TMF637 products a customer owns, one per item of a completed order.
-- (order_id, order_item_id) is unique: evt.order.saga.status.changed is delivered at least once,
-- and a redelivery must find the products the first delivery created.
CREATE TABLE products (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL,
    order_item_id VARCHAR(255) NOT NULL,
    saga_id VARCHAR(255) NOT NULL DEFAULT '',
    customer_id VARCHAR(255) NOT NULL DEFAULT '',
    offering_id VARCHAR(255) NOT NULL DEFAULT '',
    quantity INTEGER NOT NULL,
    status VARCHAR(50) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_products_order_item UNIQUE (order_id, order_item_id)
);

CREATE INDEX idx_products_customer ON products(customer_id, created_at DESC);
CREATE INDEX idx_products_created_at ON products(created_at DESC);
