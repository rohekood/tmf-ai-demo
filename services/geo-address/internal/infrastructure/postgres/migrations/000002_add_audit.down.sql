DROP TRIGGER IF EXISTS audit_trigger_addresses ON addresses;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
