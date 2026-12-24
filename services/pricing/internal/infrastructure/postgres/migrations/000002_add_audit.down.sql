DROP TRIGGER IF EXISTS audit_trigger_customer_tiers ON customer_tiers;
DROP TRIGGER IF EXISTS audit_trigger_price_lookup ON price_lookup;
DROP FUNCTION IF EXISTS audit.if_modified_func;
DROP TABLE IF EXISTS audit.logged_actions;
DROP SCHEMA IF EXISTS audit;
