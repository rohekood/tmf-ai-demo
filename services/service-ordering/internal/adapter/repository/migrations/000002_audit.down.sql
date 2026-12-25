DROP TRIGGER IF EXISTS audit_trigger ON service_order_items;
DROP TRIGGER IF EXISTS audit_trigger ON service_orders;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
