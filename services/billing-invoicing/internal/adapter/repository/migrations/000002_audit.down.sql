DROP TRIGGER IF EXISTS audit_trigger ON bill_lines;
DROP TRIGGER IF EXISTS audit_trigger ON bills;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
