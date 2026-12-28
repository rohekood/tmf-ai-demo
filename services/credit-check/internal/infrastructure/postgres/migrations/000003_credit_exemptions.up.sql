-- credit_exemptions: customers Credit Check approves without scoring, managed by an operator
-- through the admin API (never by env). One row per grant; a revoked or expired exemption stays as
-- the record of who exempted whom and why, and is never honoured again (revoked_at is set, the row
-- is not deleted). The audit trigger below records every insert, update and delete.
-- customer_id is personal data (docs/architecture/PERSONAL_DATA.md, credit-check).
CREATE TABLE credit_exemptions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id VARCHAR(255) NOT NULL CHECK (btrim(customer_id) <> ''),
    -- currency is an upper-case ISO 4217 code, or 'ALL' for every currency.
    currency VARCHAR(3) NOT NULL DEFAULT 'ALL' CHECK (currency = 'ALL' OR currency ~ '^[A-Z]{3}$'),
    reason TEXT NOT NULL CHECK (btrim(reason) <> '' AND char_length(reason) <= 500),
    granted_by VARCHAR(255) NOT NULL CHECK (btrim(granted_by) <> ''),
    -- The validity window: valid_from inclusive, valid_until exclusive, NULL = no end.
    valid_from TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    valid_until TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    revoked_by VARCHAR(255),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CHECK (valid_until IS NULL OR valid_until > valid_from),
    CHECK ((revoked_at IS NULL) = (revoked_by IS NULL))
);

-- The credit check reads a customer's exemptions on every request that is scored.
CREATE INDEX idx_credit_exemptions_customer ON credit_exemptions (customer_id) WHERE revoked_at IS NULL;
CREATE INDEX idx_credit_exemptions_created ON credit_exemptions (created_at DESC);

CREATE TRIGGER audit_trigger_credit_exemptions AFTER INSERT OR UPDATE OR DELETE ON credit_exemptions FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
