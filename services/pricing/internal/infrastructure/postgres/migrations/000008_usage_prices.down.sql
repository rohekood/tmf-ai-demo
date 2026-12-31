-- LOSSY: drops the usage price replica; it is rebuilt from the next evt.catalog.offering.* of each
-- offering (re-save the offerings), and until then Pricing answers "no usage price".
SET LOCAL lock_timeout = '5s';

DROP TRIGGER IF EXISTS audit_trigger_usage_prices ON usage_prices;
DROP TABLE IF EXISTS usage_prices;
