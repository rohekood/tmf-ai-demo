DROP TRIGGER IF EXISTS audit_trigger ON work_orders;
DROP TRIGGER IF EXISTS audit_trigger ON appointments;
DROP TRIGGER IF EXISTS audit_trigger ON technicians;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
