SET LOCAL lock_timeout = '5s';
DROP TRIGGER audit_trigger_addresses_update ON addresses;
DROP TRIGGER audit_trigger_addresses ON addresses;
CREATE TRIGGER audit_trigger_addresses AFTER INSERT OR UPDATE OR DELETE ON addresses FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
DROP INDEX idx_addresses_last_seen_at;
ALTER TABLE addresses DROP COLUMN last_seen_at;
