-- Retention of the address register (gap-025-geo-address-register-retention, docs/ARCHITECTURE.md).
-- last_seen_at is the last time the address was validated or read, kept to a one-day bucket by the
-- code (domain.TouchAfter); the pruner deletes an address not seen for the retention period.
-- Rows that exist start their clock at the migration. The column has a default, so the previous
-- release of the code (which does not know it) keeps inserting.
SET LOCAL lock_timeout = '5s';
ALTER TABLE addresses ADD COLUMN last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now();
CREATE INDEX idx_addresses_last_seen_at ON addresses (last_seen_at);

-- Touching last_seen_at must not add audit noise: a row that changed only there is not audited
-- (the audit copy would hold the street and number once more for nothing). An UPDATE that changes
-- anything else is still audited.
DROP TRIGGER audit_trigger_addresses ON addresses;
CREATE TRIGGER audit_trigger_addresses AFTER INSERT OR DELETE ON addresses FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
CREATE TRIGGER audit_trigger_addresses_update AFTER UPDATE ON addresses FOR EACH ROW
    WHEN ((to_jsonb(OLD) - 'last_seen_at') IS DISTINCT FROM (to_jsonb(NEW) - 'last_seen_at'))
    EXECUTE PROCEDURE audit.if_modified_func();
