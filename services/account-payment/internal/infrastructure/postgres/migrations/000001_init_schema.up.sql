-- billing_accounts holds the TMF666 billing accounts, one per customer: customer_id is unique,
-- so creating the account of a customer twice is a conflict, never a second account.
CREATE TABLE billing_accounts (
    id UUID PRIMARY KEY,
    customer_id VARCHAR(255) NOT NULL,
    name VARCHAR(255) NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    state VARCHAR(20) NOT NULL DEFAULT 'active' CHECK (state IN ('active')),
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_billing_accounts_customer UNIQUE (customer_id)
);

CREATE INDEX idx_billing_accounts_created_at ON billing_accounts(created_at DESC);

-- payments holds the TMF676 payments captured against a billing account. (account_id,
-- idempotency_key) is unique: a retried capture with the same key finds the payment the first
-- request stored. request_hash fingerprints the request that created the payment, so the same key
-- with a different request is told apart from a retry. amount_minor is in the minor unit of
-- currency (cents); a payment is done (captured) or declined by the gateway.
CREATE TABLE payments (
    id UUID PRIMARY KEY,
    account_id UUID NOT NULL REFERENCES billing_accounts(id),
    idempotency_key VARCHAR(255) NOT NULL,
    request_hash CHAR(64) NOT NULL,
    name VARCHAR(255) NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    payment_method_id VARCHAR(100) NOT NULL,
    currency CHAR(3) NOT NULL,
    amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
    status VARCHAR(20) NOT NULL CHECK (status IN ('done', 'declined')),
    gateway_reference VARCHAR(100) NOT NULL DEFAULT '',
    decline_reason VARCHAR(255) NOT NULL DEFAULT '',
    payment_date TIMESTAMP NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT idx_payments_account_key UNIQUE (account_id, idempotency_key)
);

CREATE INDEX idx_payments_account ON payments(account_id, created_at DESC);
