-- Canonical customer ids (PERSONAL_DATA.md 4.13). The erase, the tombstone ledger and the
-- confirmation use the canonical form of a uuid customer id (lower case, hyphenated:
-- erasure.CanonicalCustomerID), and the service now canonicalises every id it writes and matches.
-- agreements.customer_id is varchar, so rows written before may hold an id as it arrived (upper case,
-- braced, urn:uuid:, unhyphenated), which an erase by the canonical id would miss. This migration
-- rewrites them, and leaves a permanent safety net: a BEFORE INSERT OR UPDATE OF customer_id trigger
-- sets NEW.customer_id to the canonical form, so no writer (a pod of the previous release during a
-- rolling deploy, a psql seed script, a person) can store another form. The AFTER audit trigger then
-- sees the canonical id. An id that is not a uuid is only trimmed. The statements are idempotent.
--
-- The audit copies are rewritten in place as well: audit.redact_subject matches the id exactly, and
-- so does its actor pseudonymisation (audit.user_name equal to the erased customer's id), so a
-- user_name that is a uuid in another form (the customer's own signature, recorded as the actor by an
-- earlier release) is rewritten to the canonical form too. Any other actor name is left as it is.
--
-- Irreversible data change (MIGRATIONS.md s.3): deploy in a maintenance window agreed with the owner,
-- take a backup right before (BACKUP_RESTORE.md); rolling back means restoring that backup, the down
-- file does not restore the old forms of the ids. Only the rows whose id is not canonical are
-- touched, so a database that already holds canonical ids changes nothing.
--
-- The audit trigger is switched off for the rewrite (an audit row per fixed row would copy the old
-- id again). Cost: the three audit UPDATEs each scan audit.logged_actions once (filtered by
-- table_name, no index), and ALTER TABLE ... DISABLE TRIGGER takes a SHARE ROW EXCLUSIVE lock on
-- agreements for the whole transaction: agreements is small, but measure the audit scan on a
-- realistic volume before the maintenance window. The trigger below is bypassed by
-- session_replication_role = replica and by DISABLE TRIGGER, as any trigger is.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

-- The canonical form, IMMUTABLE, exactly what the Go side computes: domain.CanonicalCustomerID =
-- erasure.CanonicalCustomerID(strings.TrimSpace(id)), and google/uuid v1.6.0 Parse. Parse accepts, by
-- byte length: 36 (dashed), 36+9 (a case-insensitive "urn:uuid:" prefix and the dashed form), 36+2
-- (any one byte before and after the dashed form: Parse drops the first byte and ignores the last,
-- braces are not checked; a multi-byte character at either end fails, so both must be ASCII) and 32
-- (hex only). Anything else is returned as trimmed. TrimSpace trims the Unicode White_Space set
-- (btrim of the same characters; \v is U+000B, which a Postgres E'' string has no escape for).
CREATE OR REPLACE FUNCTION canonical_customer_id(id text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
SET search_path = pg_catalog, pg_temp
AS $fn$
    SELECT CASE
        WHEN t ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(t)
        WHEN t ~ '^[uU][rR][nN]:[uU][uU][iI][dD]:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$' THEN lower(substr(t, 10))
        WHEN t ~ '^[\x01-\x7f][0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}[\x01-\x7f]$' THEN lower(substr(t, 2, 36))
        WHEN t ~ '^[0-9a-fA-F]{32}$' THEN lower(substr(t, 1, 8) || '-' || substr(t, 9, 4) || '-' || substr(t, 13, 4) || '-' || substr(t, 17, 4) || '-' || substr(t, 21))
        ELSE t
    END
    FROM (SELECT btrim(id, E' \t\n\u000b\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000') AS t) AS s
$fn$;

-- No pinned search_path and no schema prefix: the function is found the way the table is, so a
-- deployment that does not use the public schema is not broken on every write. It runs as the
-- invoker and touches nothing but NEW.
CREATE OR REPLACE FUNCTION canonicalise_customer_id() RETURNS trigger
LANGUAGE plpgsql
AS $fn$
BEGIN
    NEW.customer_id := canonical_customer_id(NEW.customer_id);
    RETURN NEW;
END
$fn$;

ALTER TABLE agreements DISABLE TRIGGER audit_trigger_agreements;

UPDATE agreements SET customer_id = canonical_customer_id(customer_id)
WHERE customer_id <> canonical_customer_id(customer_id);

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name = 'agreements'
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name = 'agreements'
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

-- A user_name that is a uuid in another form (never staff or system names, which are not uuids).
UPDATE audit.logged_actions
SET user_name = canonical_customer_id(user_name)
WHERE table_name = 'agreements'
  AND user_name <> canonical_customer_id(user_name)
  AND canonical_customer_id(user_name) ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$';

ALTER TABLE agreements ENABLE TRIGGER audit_trigger_agreements;

-- The permanent safety net (see the header). Named so that it fires before any other BEFORE trigger.
DROP TRIGGER IF EXISTS a_canonical_customer_id ON agreements;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON agreements
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
