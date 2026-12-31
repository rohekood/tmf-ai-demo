-- LOSSY: the date and the reason of each item's cancellation are dropped; the items stay cancelled.
-- An order that is completed with a cancelled item (the delete action) is not representable by the
-- previous release: roll back past this version only with a backup taken first.
ALTER TABLE resource_order_items
    DROP COLUMN cancelled_at,
    DROP COLUMN cancellation_reason;
