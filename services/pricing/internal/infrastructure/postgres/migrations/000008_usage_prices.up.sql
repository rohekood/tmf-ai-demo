-- The usage prices of an offering (TMF620 productOfferingPrice entries of priceType "usage", the
-- usage type being the price's unitOfMeasure), as the catalog's offering events carry them. One
-- row per offering holds the whole set, so an event replaces it atomically:
-- prices = [{"usageType", "unitAmount" (decimal string, per unit of the type, up to 6 decimals),
-- "currency", "taxCategory"}]. Rows are ordered by source_updated_at like every replica (the
-- offering's lastUpdate / deletedAt); active = false is a tombstone (offering deleted) that
-- keeps an older event from bringing the prices back. Expand step: a new table, nothing reads
-- it in the previous release.
SET LOCAL lock_timeout = '5s';

CREATE TABLE usage_prices (
    offering_id UUID PRIMARY KEY, -- Offering ID
    prices JSONB NOT NULL DEFAULT '[]',
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
    source_updated_at TIMESTAMPTZ NOT NULL,
    active BOOLEAN NOT NULL DEFAULT TRUE
);

CREATE TRIGGER audit_trigger_usage_prices AFTER INSERT OR UPDATE OR DELETE ON usage_prices FOR EACH ROW EXECUTE PROCEDURE audit.if_modified_func();
