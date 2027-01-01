-- LOSSY: the marker of anonymised accounts is dropped, so the retention job can no longer tell them from live ones; rolling back past this version needs a backup first.
SET LOCAL lock_timeout = '5s';
DROP INDEX IF EXISTS idx_billing_accounts_erased;
ALTER TABLE billing_accounts DROP COLUMN IF EXISTS erased_at;
