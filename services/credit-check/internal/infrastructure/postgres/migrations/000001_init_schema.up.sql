-- credit_history is the credit-history store of Credit Check: what an outside credit agency would
-- report about a customer. One row per customer; a customer with no row has a clean record
-- (no defaults, no arrears, a tenure of 0). The service only reads it: rows are written by the
-- platform operator (scripts/seed/seed-credit-history.sh), there is no public write path.
CREATE TABLE credit_history (
    customer_id VARCHAR(255) PRIMARY KEY,
    -- customer_since is where the customer's tenure counts from; NULL = unknown (tenure 0).
    customer_since TIMESTAMPTZ,
    defaults_last_24_months INTEGER NOT NULL DEFAULT 0 CHECK (defaults_last_24_months >= 0),
    -- arrears_amount is the overdue balance in the currency of the customer's market.
    arrears_amount NUMERIC(14, 2) NOT NULL DEFAULT 0 CHECK (arrears_amount >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
