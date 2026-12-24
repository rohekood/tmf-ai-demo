-- Order-safe replicas. source_updated_at is the producer's own timestamp of the state a row
-- holds (the offering's lastUpdate, the customer's updatedAt); an event only replaces a row
-- when its timestamp is strictly newer, so a redelivered or out-of-order older event cannot
-- overwrite newer state and a redelivery of the same event is a no-op. Existing rows get the
-- epoch, so the first event after the migration replaces them.
ALTER TABLE price_lookup
    ADD COLUMN source_updated_at TIMESTAMPTZ NOT NULL DEFAULT 'epoch',
    -- active is false once the offering lost its price or was deleted: the row stays as a
    -- tombstone (with its source_updated_at) so an older event arriving later cannot bring the
    -- price back, but it no longer prices carts.
    ADD COLUMN active BOOLEAN NOT NULL DEFAULT TRUE;

ALTER TABLE customer_tiers
    ADD COLUMN source_updated_at TIMESTAMPTZ NOT NULL DEFAULT 'epoch';
