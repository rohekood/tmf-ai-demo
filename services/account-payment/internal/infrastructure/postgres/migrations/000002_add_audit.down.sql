DROP TRIGGER IF EXISTS audit_trigger_billing_accounts ON billing_accounts;
DROP TRIGGER IF EXISTS audit_trigger_payments ON payments;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
