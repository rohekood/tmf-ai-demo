-- product_orders holds the TMF622 ProductOrder created for a checkout saga. saga_id is unique:
-- cmd.order.management.create is delivered at least once, and a redelivery must find the order the
-- first delivery created instead of creating a second one.
CREATE TABLE product_orders (
    id UUID PRIMARY KEY,
    saga_id UUID NOT NULL UNIQUE,
    cart_id VARCHAR(255) NOT NULL DEFAULT '',
    customer_id VARCHAR(255) NOT NULL DEFAULT '',
    state VARCHAR(50) NOT NULL,
    cart JSONB NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX idx_product_orders_created_at ON product_orders(created_at DESC);

CREATE TABLE outbox_events (
    id UUID PRIMARY KEY,
    topic VARCHAR(255) NOT NULL,
    payload JSONB NOT NULL,
    status VARCHAR(50) DEFAULT 'PENDING',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    -- Identity and correlation of the message that produced the event: only the keys user,
    -- X-User-ID and X-Correlation-ID (docs/design/01_architecture_eda.md s.4.2, GAP-012), never
    -- an Authorization token. NULL when the message carried none.
    headers JSONB
);

CREATE INDEX idx_outbox_status ON outbox_events(status);
