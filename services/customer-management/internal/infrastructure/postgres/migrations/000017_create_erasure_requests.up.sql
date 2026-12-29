-- Completion ledger of GDPR erasures (docs/architecture/PERSONAL_DATA.md 4.10 and 4.11). One row per
-- erasure request, created in state 'committed' after authentication, authorisation and the existence
-- check pass: it is the durable retry record of the erasure journal's committed intent. The clear
-- customer id is never stored: customer_ref is the HMAC (ERASURE_REF_KEY) and id_encrypted the id
-- sealed under ERASURE_LEDGER_KEY (erasure.Keys.SealID), both kept as long as the tombstone ledger.
--
-- States (erasure.GuardedDelete / GuardedVoid enforce the transitions under the row lock):
--   committed  intent recorded, the journal entry and the delete are retried until they succeed
--   deleted    the delete transaction committed and evt.customer.deleted is in the outbox
--   completed  every expected service confirmed (evt.privacy.customer.erased)
--   voided     cancelled before the delete, a signed void entry is in the journal
CREATE TABLE IF NOT EXISTS erasure_requests (
    request_id        TEXT PRIMARY KEY,
    customer_ref      TEXT NOT NULL,
    id_encrypted      TEXT NOT NULL,
    key_version       TEXT NOT NULL,
    state             TEXT NOT NULL CHECK (state IN ('committed', 'deleted', 'completed', 'voided')),
    -- The KIND of requester, never an identifier: self-service erasure is requested by the data
    -- subject, whose own id would then sit in a ledger that is kept and restored from backups.
    requested_by      TEXT NOT NULL CHECK (requested_by IN ('self', 'staff', 'system')),
    requested_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at        TIMESTAMPTZ,
    completed_at      TIMESTAMPTZ,
    voided_at         TIMESTAMPTZ,
    void_reason       TEXT,
    voided_by         TEXT,
    void_approved_by  TEXT,
    -- ERASURE_EXPECTED_SERVICES at the time of the request: a service that never confirms stays visible.
    expected_services JSONB NOT NULL DEFAULT '[]'::jsonb,
    -- service -> {"outcome": ..., "erasedAt": ..., "receivedAt": ...}
    confirmations     JSONB NOT NULL DEFAULT '{}'::jsonb,
    attempts          INTEGER NOT NULL DEFAULT 0,
    last_attempt_at   TIMESTAMPTZ,
    -- Why the last attempt failed. Never personal data: errors name tables and causes, not values.
    last_error        TEXT
);

-- One committed request per customer: a repeated command, a party deletion and the replay all find
-- it. A deleted request is no longer unique: its customer is gone, and one created again with the same
-- id is erased by a new request.
CREATE UNIQUE INDEX IF NOT EXISTS idx_erasure_requests_open_ref
    ON erasure_requests (customer_ref) WHERE state = 'committed';
CREATE INDEX IF NOT EXISTS idx_erasure_requests_ref ON erasure_requests (customer_ref, requested_at);
-- The retry worker and the pending gauge read the unfinished rows only.
CREATE INDEX IF NOT EXISTS idx_erasure_requests_unfinished
    ON erasure_requests (requested_at) WHERE state IN ('committed', 'deleted');

-- Audited like every table of the service. Every write of the erase path runs as the service's system
-- user (app.current_user = system.customer-management), so user_name never names the data subject; only
-- an operator's erasure-void is attributed to the operator (staff, through voided_by).
CREATE TRIGGER audit_trigger AFTER INSERT OR UPDATE OR DELETE ON erasure_requests
    FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
