-- agreements holds the TMF651 customer agreements, one per completed order. order_id is unique:
-- evt.order.saga.status.changed is delivered at least once, and a redelivery must find the
-- agreement the first delivery created. items and terms are JSON arrays stored with the agreement,
-- so changing the standard terms later never rewrites an agreement already signed. The TMF651
-- status is derived from signature_state, it is not stored.
CREATE TABLE agreements (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL,
    saga_id VARCHAR(255) NOT NULL DEFAULT '',
    customer_id VARCHAR(255) NOT NULL DEFAULT '',
    name VARCHAR(255) NOT NULL,
    agreement_type VARCHAR(50) NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    items JSONB NOT NULL DEFAULT '[]',
    terms JSONB NOT NULL DEFAULT '[]',
    valid_from TIMESTAMP NOT NULL,
    valid_until TIMESTAMP NOT NULL,
    signature_state VARCHAR(20) NOT NULL DEFAULT 'awaiting' CHECK (signature_state IN ('awaiting', 'signed', 'declined')),
    signature_representation VARCHAR(20) NOT NULL DEFAULT '',
    signed_at TIMESTAMP,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_agreements_order UNIQUE (order_id)
);

CREATE INDEX idx_agreements_customer ON agreements(customer_id, created_at DESC);
CREATE INDEX idx_agreements_created_at ON agreements(created_at DESC);
