-- Canonical customer ids (the gap-025 API auth follow-up). The REST API compares the token's customer
-- claim and the filter in the canonical form (domain.CanonicalCustomerID = erasure.CanonicalCustomerID of
-- the trimmed id: lower case, hyphenated), but the ids were stored as the event carried them, so a
-- record stored under another spelling (upper case, braced, urn:uuid:, unhyphenated) was invisible to
-- its own customer. The service now canonicalises every id it writes and matches, and this migration
-- rewrites the rows written before and leaves a permanent safety net: a BEFORE INSERT OR UPDATE OF
-- customer_id trigger on each table sets NEW.customer_id to the canonical form, so no writer (a pod of
-- the previous release during a rolling deploy, a psql seed script, a person) can store another form. A
-- BEFORE trigger runs before the ON CONFLICT arbiter, so an upsert from an old pod merges into the
-- canonical row, and the AFTER audit trigger sees the canonical id. An id that is not a uuid is only
-- trimmed. The statements are idempotent. The same function as agreement 000008, credit-check 000008.
--
-- Unique keys: loyalty_accounts has one row per customer, so two rows that differ only in form are
-- merged into one under the canonical id (the id and created_at of the earliest, the sum of the
-- balances, the latest updated_at; the points ledger loyalty_transactions is untouched, so the balance
-- stays the sum of it). loyalty_transactions is unique per customer and reference: the same
-- redemption reference under two spellings of one customer cannot be merged (it spent twice), so the
-- migration fails with a message for an operator to resolve by hand (procedure: docs/ARCHITECTURE.md
-- section 8.1). The others carry no unique key on
-- the customer and are only renamed.
--
-- Irreversible data change (MIGRATIONS.md s.3): deploy in a maintenance window agreed with the owner,
-- take a backup right before (BACKUP_RESTORE.md); rolling back means restoring that backup, the down
-- file does not restore the old forms of the ids or the merged accounts. Only the rows whose id is
-- not canonical are touched, so a database that already holds canonical ids changes nothing.
--
-- The audit triggers are switched off for the rewrite (an audit row per fixed row would copy the old id
-- again) and the audit copies are rewritten in place instead, so audit.redact_subject-style matching on
-- the exact id finds them. ALTER TABLE ... DISABLE TRIGGER takes a SHARE ROW EXCLUSIVE lock on the
-- tables for the whole transaction, and the audit UPDATEs scan audit.logged_actions once each (no
-- index on table_name): measure on a realistic volume before the maintenance window. Lock order, the
-- maintenance window and the recovery after a failure (schema_migrations is left dirty at 8): docs/ARCHITECTURE.md section 8.1.
--
-- The merge of the loyalty_accounts rows is not itself audited: the rows are deleted and re-inserted
-- with the audit trigger off, so audit.logged_actions holds no row saying "accounts A and B were merged".
-- The history of the surviving id and of each merged-away id is kept (only rewritten to the canonical
-- customer id); the merge is recorded here and in docs/ARCHITECTURE.md section 8.1 instead.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION canonical_customer_id(id text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $fn$
    SELECT CASE
        WHEN t ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(t)
        WHEN t ~ '^[uU][rR][nN]:[uU][uU][iI][dD]:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(substr(t, 10))
        WHEN t ~ '^\{[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}$' THEN lower(substr(t, 2, 36))
        WHEN t ~ '^[0-9a-fA-F]{32}$' THEN lower(substr(t, 1, 8) || '-' || substr(t, 9, 4) || '-' || substr(t, 13, 4) || '-' || substr(t, 17, 4) || '-' || substr(t, 21))
        ELSE t
    END
    FROM (SELECT btrim(id, E' \t\n\u000b\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000') AS t) AS s
$fn$;

-- Runs as the invoker and touches nothing but NEW; the schema of the function is named so the pinned
-- search_path (which excludes the application schema) still finds it.
CREATE OR REPLACE FUNCTION canonicalise_customer_id() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $fn$
BEGIN
    NEW.customer_id := public.canonical_customer_id(NEW.customer_id);
    RETURN NEW;
END
$fn$;

DO $check$
DECLARE
    n bigint;
BEGIN
    SELECT count(*) INTO n FROM (
        SELECT 1 FROM loyalty_transactions
        WHERE reference IS NOT NULL
        GROUP BY canonical_customer_id(customer_id), reference
        HAVING count(*) > 1
    ) AS dup;
    IF n > 0 THEN
        RAISE EXCEPTION 'canonical_customer_id: % redemption reference(s) of loyalty_transactions exist under two spellings of one customer id; resolve them by hand', n;
    END IF;
END
$check$;

ALTER TABLE communication_messages DISABLE TRIGGER audit_trigger;
ALTER TABLE loyalty_accounts DISABLE TRIGGER audit_trigger;
ALTER TABLE loyalty_accruals DISABLE TRIGGER audit_trigger;
ALTER TABLE loyalty_transactions DISABLE TRIGGER audit_trigger;
ALTER TABLE dead_lettered_completions DISABLE TRIGGER audit_trigger;

UPDATE communication_messages SET customer_id = canonical_customer_id(customer_id)
WHERE customer_id <> canonical_customer_id(customer_id);

UPDATE loyalty_accruals SET customer_id = canonical_customer_id(customer_id)
WHERE customer_id <> canonical_customer_id(customer_id);

UPDATE loyalty_transactions SET customer_id = canonical_customer_id(customer_id)
WHERE customer_id <> canonical_customer_id(customer_id);

UPDATE dead_lettered_completions SET customer_id = canonical_customer_id(customer_id)
WHERE customer_id <> canonical_customer_id(customer_id);

DROP TABLE IF EXISTS pg_temp.loyalty_accounts_merged;
CREATE TEMPORARY TABLE loyalty_accounts_merged AS
SELECT (array_agg(id ORDER BY created_at, id))[1] AS id,
       canonical_customer_id(customer_id) AS customer_id,
       sum(balance)::bigint AS balance,
       min(created_at) AS created_at,
       max(updated_at) AS updated_at
FROM loyalty_accounts
WHERE canonical_customer_id(customer_id) IN (
    SELECT canonical_customer_id(customer_id) FROM loyalty_accounts
    WHERE customer_id <> canonical_customer_id(customer_id))
GROUP BY canonical_customer_id(customer_id);

DELETE FROM loyalty_accounts
WHERE canonical_customer_id(customer_id) IN (SELECT customer_id FROM loyalty_accounts_merged);

INSERT INTO loyalty_accounts (id, customer_id, balance, created_at, updated_at)
SELECT id, customer_id, balance, created_at, updated_at FROM loyalty_accounts_merged;

DROP TABLE loyalty_accounts_merged;

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name = 'communication_messages'
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name = 'communication_messages'
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name = 'loyalty_accounts'
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name = 'loyalty_accounts'
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name = 'loyalty_accruals'
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name = 'loyalty_accruals'
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name = 'loyalty_transactions'
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name = 'loyalty_transactions'
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name = 'dead_lettered_completions'
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name = 'dead_lettered_completions'
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

ALTER TABLE communication_messages ENABLE TRIGGER audit_trigger;
ALTER TABLE loyalty_accounts ENABLE TRIGGER audit_trigger;
ALTER TABLE loyalty_accruals ENABLE TRIGGER audit_trigger;
ALTER TABLE loyalty_transactions ENABLE TRIGGER audit_trigger;
ALTER TABLE dead_lettered_completions ENABLE TRIGGER audit_trigger;

-- The permanent safety net (see the header). Named so that it fires before any other BEFORE trigger.
DROP TRIGGER IF EXISTS a_canonical_customer_id ON communication_messages;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON communication_messages
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
DROP TRIGGER IF EXISTS a_canonical_customer_id ON loyalty_accounts;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON loyalty_accounts
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
DROP TRIGGER IF EXISTS a_canonical_customer_id ON loyalty_accruals;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON loyalty_accruals
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
DROP TRIGGER IF EXISTS a_canonical_customer_id ON loyalty_transactions;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON loyalty_transactions
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
DROP TRIGGER IF EXISTS a_canonical_customer_id ON dead_lettered_completions;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON dead_lettered_completions
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
