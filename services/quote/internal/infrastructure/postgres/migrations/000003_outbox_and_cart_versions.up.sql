-- outbox_events is the transactional outbox: evt.quote.accepted is written in the transaction that
-- accepts the quote and relayed to the broker by the outbox worker (at-least-once).
CREATE TABLE outbox_events (
    id UUID PRIMARY KEY,
    topic VARCHAR(255) NOT NULL,
    payload JSONB NOT NULL,
    status VARCHAR(50) DEFAULT 'PENDING',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- Partial: the relay only reads unpublished rows (a handful), however large the table of
-- PUBLISHED rows grows.
CREATE INDEX idx_outbox_pending ON outbox_events (created_at) WHERE status = 'PENDING';

-- cart_versions is the highest cart version announced per cart (evt.cart.session.updated): a quote
-- is refused while the priced replica is older than this (the cart changed, Pricing has not
-- answered yet).
CREATE TABLE cart_versions (
    cart_id VARCHAR(255) PRIMARY KEY,
    version INTEGER NOT NULL,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- The pruner of closed or abandoned carts deletes by age.
CREATE INDEX idx_cart_versions_updated_at ON cart_versions(updated_at);
CREATE INDEX idx_priced_carts_updated_at ON priced_carts(updated_at);
