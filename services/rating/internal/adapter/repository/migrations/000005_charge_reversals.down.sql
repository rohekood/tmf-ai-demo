-- LOSSY: deletes every charge reversal, so the charges of cancelled orders count as charged again. Back up first.
SET LOCAL lock_timeout = '5s';
DROP TRIGGER IF EXISTS audit_trigger ON charge_reversals;
DROP TABLE charge_reversals;
