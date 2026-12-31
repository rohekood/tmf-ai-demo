DROP INDEX IF EXISTS idx_credit_history_restricted;
ALTER TABLE credit_history DROP COLUMN IF EXISTS erasure_requested_at;
