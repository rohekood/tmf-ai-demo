-- decompositions holds the result of decomposing one completed product order into the service
-- order Order Decomposition commanded. order_id is unique: evt.order.management.completed is
-- delivered at least once, and a redelivery must find the decomposition the first delivery stored
-- (and queue no second command). service_order is the command payload, kept for audit and replay;
-- unmapped_items are the product order items no decomposition rule covered.
CREATE TABLE decompositions (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL,
    saga_id VARCHAR(255) NOT NULL DEFAULT '',
    customer_id VARCHAR(255) NOT NULL DEFAULT '',
    service_order JSONB NOT NULL,
    unmapped_items JSONB NOT NULL DEFAULT '[]',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_decompositions_order UNIQUE (order_id)
);

-- The transactional outbox: the service-order command is queued in the transaction that stores
-- the decomposition and relayed to the broker afterwards.
CREATE TABLE outbox_events (
    id UUID PRIMARY KEY,
    topic VARCHAR(255) NOT NULL,
    payload JSONB NOT NULL,
    status VARCHAR(50) DEFAULT 'PENDING',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    -- Identity and correlation of the message that produced the event: only the keys user,
    -- X-User-ID and X-Correlation-ID (docs/design/01_architecture_eda.md s.4.2), never an
    -- Authorization token. NULL when the message carried none.
    headers JSONB
);

CREATE INDEX idx_outbox_status ON outbox_events(status);
-- The outbox pruner deletes PUBLISHED rows by age; partial, so the index holds only those rows.
CREATE INDEX idx_outbox_published ON outbox_events (created_at) WHERE status = 'PUBLISHED';
