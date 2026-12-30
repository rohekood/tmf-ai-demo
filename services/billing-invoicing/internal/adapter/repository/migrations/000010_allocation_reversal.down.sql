-- Lossy: the record of reversed payments goes. A reversed allocation no longer pays its bill (the
-- bill's paid_minor and carried credit already exclude it), so its row is deleted rather than turned
-- back into an active one: the allocations left still add up to the bill's books.
DELETE FROM payment_allocations WHERE reversed_at IS NOT NULL;
ALTER TABLE payment_allocations
    DROP CONSTRAINT IF EXISTS payment_allocations_reversal_chk,
    DROP COLUMN IF EXISTS reversed_status,
    DROP COLUMN IF EXISTS reversed_at;
