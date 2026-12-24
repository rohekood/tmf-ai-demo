-- Recreates pending_orders exactly as migration 000003 defined it, so a rollback to an image that
-- still reads it finds the table (empty: the rows were dropped).
CREATE TABLE pending_orders (
    order_id UUID PRIMARY KEY,
    saga_id VARCHAR(255) NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
