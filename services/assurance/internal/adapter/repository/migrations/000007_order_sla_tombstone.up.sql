-- gap-025-assurance-b2b-order-sla-followups-followups-followups: an explicit tombstone marker. The
-- 000006 down tells a tombstone from a pending row closed by its end event by customer_id = '' AND
-- closed_at = placed_at, which a row closed in the very instant it was placed would also match.
-- Only NewOrderTombstone sets this column. Backfill: the rows that heuristic matches today.
ALTER TABLE order_slas ADD COLUMN tombstone boolean NOT NULL DEFAULT false;
UPDATE order_slas SET tombstone = true
WHERE status IN ('fulfilled', 'cancelled') AND customer_id = '' AND closed_at = placed_at;
