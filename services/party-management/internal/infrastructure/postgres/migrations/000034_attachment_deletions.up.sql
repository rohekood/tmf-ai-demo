SET LOCAL lock_timeout = '5s';
-- Work queue of the external attachment objects of erased persons (docs/interfaces/external/
-- attachment-storage.md). The erase transaction inserts one row per party_attachments row whose
-- ref_type is not Internal; the worker deletes the object through the attachment store port and
-- then nulls ref_id and sets deleted_at, so the reference is gone from the database as soon as the
-- object is. The confirmation of the erase is written, and the rows are removed, when every row of
-- the customer_ref is deleted: until then the completion ledger stays pending.
-- customer_ref is hex(HMAC-SHA-256(customer id, ERASURE_REF_KEY)), never the id.
-- Not audited, like outbox_events: a transient work queue whose audit copy would keep the
-- reference the queue exists to delete.
-- MIGRATIONS.md s.1: a new table only; the previous image never reads or writes it, and keeps
-- erasing as before (it logs the references, the manual step of the old runbook).
CREATE TABLE IF NOT EXISTS attachment_deletions (
    id              text PRIMARY KEY,
    customer_ref    text NOT NULL,
    ref_type        text NOT NULL,
    ref_id          varchar(2048),
    attempts        integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    deleted_at      timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT attachment_deletions_ref_until_deleted CHECK ((deleted_at IS NULL) = (ref_id IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_attachment_deletions_customer_ref ON attachment_deletions (customer_ref);
CREATE INDEX IF NOT EXISTS idx_attachment_deletions_due ON attachment_deletions (next_attempt_at) WHERE deleted_at IS NULL;
