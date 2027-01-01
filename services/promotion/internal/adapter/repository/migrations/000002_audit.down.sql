-- LOSSY: the audit log (audit.logged_actions) is dropped; rolling back past this version needs a backup first.
DROP TRIGGER IF EXISTS audit_trigger ON promotion_actions;
DROP TRIGGER IF EXISTS audit_trigger ON promotion_patterns;
DROP TRIGGER IF EXISTS audit_trigger ON promotions;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
