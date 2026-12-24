-- pending_orders holds the completed orders whose agreement could not be created yet (Order
-- Management unreachable, a database failure): the consumer records an order here before it
-- returns the failure, so the order survives the dead-lettering of its event, and the reconciler
-- retries it until the agreement exists.
CREATE TABLE pending_orders (
    order_id UUID PRIMARY KEY,
    saga_id VARCHAR(255) NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
