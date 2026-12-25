DROP TRIGGER IF EXISTS audit_trigger ON resource_order_items;
DROP TRIGGER IF EXISTS audit_trigger ON resource_orders;
DROP TRIGGER IF EXISTS audit_trigger ON pool_items;
DROP TRIGGER IF EXISTS audit_trigger ON resource_specifications;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
