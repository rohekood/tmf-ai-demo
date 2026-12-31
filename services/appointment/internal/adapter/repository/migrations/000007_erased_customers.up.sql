-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

-- Tombstone ledger (PERSONAL_DATA.md 4.5). customer_ref is hex(HMAC-SHA-256(customer id,
-- ERASURE_REF_KEY)), never the id. Written by the erase transaction only, never by a journal entry.
CREATE TABLE IF NOT EXISTS erased_customers (
    customer_ref text PRIMARY KEY,
    erased_at    timestamptz NOT NULL DEFAULT now()
);
