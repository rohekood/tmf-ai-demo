-- Contract step of migration 000006 (docs/architecture/MIGRATIONS.md s.3): an item is cancelled
-- exactly when it has a cancellation date. The release before the delete action (PR #943) cancelled
-- items without a date, so this file ships only after that release is on every replica and no
-- rollback to it is wanted: an older pod that cancels an order from now on fails its transaction
-- on this constraint. Added NOT VALID (no scan of the table, rows already stored are not checked,
-- every new or updated row is); 000008 backfills what slipped through and validates it.
SET LOCAL lock_timeout = '5s';

ALTER TABLE resource_order_items
    ADD CONSTRAINT resource_order_items_cancelled_at_check
    CHECK ((state = 'cancelled') = (cancelled_at IS NOT NULL)) NOT VALID;
