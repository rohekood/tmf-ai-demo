-- price_lookup is Pricing's local replica of the catalog's offering prices, fed from
-- evt.catalog.offering.created|updated (pure EDA: Pricing never calls the catalog).
CREATE TABLE price_lookup (
    id UUID PRIMARY KEY, -- Offering ID
    amount DECIMAL(10, 2) NOT NULL,
    currency CHAR(3) NOT NULL,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

-- customer_tiers is the replica of each customer's tier (the "tier" characteristic), fed from
-- evt.customer.created|updated. The tier decides the customer-tier discount.
CREATE TABLE customer_tiers (
    id UUID PRIMARY KEY, -- Customer ID
    tier VARCHAR(50) NOT NULL,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);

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
