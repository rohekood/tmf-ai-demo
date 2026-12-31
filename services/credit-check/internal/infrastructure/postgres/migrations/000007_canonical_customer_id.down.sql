-- NO-OP FOR THE DATA, deliberately (MIGRATIONS.md s.4): the up migration rewrote the ids to the canonical
-- form and merged rows that differed only in the form of the id; the original forms are not kept, so
-- there is nothing to restore (rollback means restore from the backup taken before the deploy). The
-- canonical ids are valid for the previous release of the code. Only the safety-net triggers and
-- functions are dropped, so a developer's database can walk down and up again.
DROP TRIGGER IF EXISTS a_canonical_customer_id ON credit_history;
DROP TRIGGER IF EXISTS a_canonical_customer_id ON credit_exemptions;
DROP FUNCTION IF EXISTS canonicalise_customer_id();
DROP FUNCTION IF EXISTS canonical_customer_id(text);
