-- A billing account anonymised by a customer's erasure (PERSONAL_DATA.md 4.6) is kept for the legal
-- period and then deleted by the retention job; erased_at marks it, and is NULL for every account of a
-- customer that exists. Expand step: a nullable column, so the previous release's code is unaffected.
SET LOCAL lock_timeout = '5s';
ALTER TABLE billing_accounts ADD COLUMN erased_at TIMESTAMPTZ NULL;
-- The retention job reads only anonymised accounts; the partial index keeps that cheap.
CREATE INDEX idx_billing_accounts_erased ON billing_accounts (created_at) WHERE erased_at IS NOT NULL;
