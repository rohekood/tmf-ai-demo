-- priced_carts is the replica of the carts Pricing priced (evt.cart.session.priced): one row per
-- cart, replaced only by the same or a newer cart version.
CREATE TABLE priced_carts (
    cart_id VARCHAR(255) PRIMARY KEY,
    customer_id VARCHAR(255) NOT NULL DEFAULT '',
    version INTEGER NOT NULL,
    items JSONB NOT NULL,
    net_amount NUMERIC(14, 2) NOT NULL,
    tax_amount NUMERIC(14, 2) NOT NULL,
    gross_amount NUMERIC(14, 2) NOT NULL,
    tax_rate NUMERIC(8, 4) NOT NULL,
    currency VARCHAR(10) NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- quotes holds the TMF648 quotes: a snapshot of a priced cart with a validity window. state is
-- the stored state (approved, accepted); an expired quote is reported as cancelled by the API.
CREATE TABLE quotes (
    id UUID PRIMARY KEY,
    cart_id VARCHAR(255) NOT NULL,
    cart_version INTEGER NOT NULL,
    customer_id VARCHAR(255) NOT NULL DEFAULT '',
    state VARCHAR(50) NOT NULL,
    items JSONB NOT NULL,
    net_amount NUMERIC(14, 2) NOT NULL,
    tax_amount NUMERIC(14, 2) NOT NULL,
    gross_amount NUMERIC(14, 2) NOT NULL,
    tax_rate NUMERIC(8, 4) NOT NULL,
    currency VARCHAR(10) NOT NULL DEFAULT '',
    valid_until TIMESTAMPTZ NOT NULL,
    accepted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX idx_quotes_customer ON quotes(customer_id, created_at DESC);
CREATE INDEX idx_quotes_created_at ON quotes(created_at DESC);
