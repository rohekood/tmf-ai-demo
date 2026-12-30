-- The 000006 down (run next) deletes rows with customer_id = '' AND closed_at = placed_at as
-- tombstones. Move the close of a row that is not a tombstone one microsecond later, so a real
-- close in the placement instant is not mistaken for one, then drop the marker.
UPDATE order_slas SET closed_at = closed_at + interval '1 microsecond'
WHERE NOT tombstone AND customer_id = '' AND closed_at = placed_at;
ALTER TABLE order_slas DROP COLUMN tombstone;
