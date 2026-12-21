-- The id of the order Order Management created for the saga, recorded when the
-- saga completes (evt.order.management.created) and returned by
-- query.pocv.saga.get. NULL until then. Idempotent, like the other migrations:
-- a database created from the gorm model already holds the column.
ALTER TABLE saga_instances ADD COLUMN IF NOT EXISTS order_id UUID;
