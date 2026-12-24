DROP TRIGGER IF EXISTS audit_trigger_decompositions ON decompositions;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
