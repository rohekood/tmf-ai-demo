-- Lease ownership: every claim stamps the row with a fresh token, and the worker
-- only marks or releases a row while the token is still its own. Without it, a
-- worker whose lease expired (and whose row was reclaimed by another) could
-- overwrite the new holder's claim.
ALTER TABLE outbox_events ADD COLUMN IF NOT EXISTS claim_token UUID;

COMMENT ON COLUMN outbox_events.claim_token IS 'While status is IN_FLIGHT: identifies the claim; mark-published and release only apply to the holder of this token';
