DROP TRIGGER IF EXISTS audit_trigger ON loyalty_accruals;
DROP TRIGGER IF EXISTS audit_trigger ON loyalty_accounts;
DROP TRIGGER IF EXISTS audit_trigger ON communication_messages;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
