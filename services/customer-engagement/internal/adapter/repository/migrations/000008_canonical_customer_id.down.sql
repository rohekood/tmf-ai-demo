-- NO-OP FOR THE DATA, deliberately (MIGRATIONS.md s.4): the up migration rewrote the ids to the canonical
-- form and merged the accounts; the original forms are not kept, so there is nothing to restore
-- (rollback means restore from the backup taken before the deploy). The canonical ids are valid for the
-- previous release of the code. Only the safety-net triggers and the functions are dropped, so a
-- developer's database can walk down and up again.
SET LOCAL lock_timeout = '5s';

DROP TRIGGER IF EXISTS a_canonical_customer_id ON communication_messages;
DROP TRIGGER IF EXISTS a_canonical_customer_id ON loyalty_accounts;
DROP TRIGGER IF EXISTS a_canonical_customer_id ON loyalty_accruals;
DROP TRIGGER IF EXISTS a_canonical_customer_id ON loyalty_transactions;
DROP TRIGGER IF EXISTS a_canonical_customer_id ON dead_lettered_completions;
DROP FUNCTION IF EXISTS canonicalise_customer_id();
DROP FUNCTION IF EXISTS canonical_customer_id(text);
