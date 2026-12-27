DROP INDEX IF EXISTS idx_services_product_order;
DROP TRIGGER IF EXISTS audit_trigger_cancelled_product_orders ON cancelled_product_orders;
DROP TABLE IF EXISTS cancelled_product_orders;
