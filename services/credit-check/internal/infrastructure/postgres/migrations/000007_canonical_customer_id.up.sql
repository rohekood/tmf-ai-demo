-- Canonical customer ids (PERSONAL_DATA.md 4.13). The erase, the tombstone ledger and the
-- confirmation use the canonical form of a uuid customer id (lower case, hyphenated: erasure.CanonicalCustomerID),
-- and the service now canonicalises every id it writes and matches. These columns are varchar, so
-- rows written before may hold an id as it arrived (upper case, braced, urn:uuid:, unhyphenated),
-- which an erase by the canonical id would miss. This migration rewrites them, in the same form, and
-- leaves a permanent safety net: a BEFORE INSERT OR UPDATE OF customer_id trigger on both tables sets
-- NEW.customer_id to the canonical form, so no writer (a pod of the previous release during a rolling
-- deploy, the psql seed script, a person) can store another form. A BEFORE trigger runs before the
-- ON CONFLICT arbiter, so an upsert from an old pod merges into the canonical row, and the AFTER audit
-- trigger sees the canonical id. An id that is not a uuid is only trimmed. The statements are idempotent.
--
-- Irreversible data merge (MIGRATIONS.md s.3): deploy in a maintenance window agreed with the owner,
-- take a backup right before (BACKUP_RESTORE.md); rolling back means restoring that backup, the down
-- file does not restore the old forms of the ids or the merged rows.
--
-- The audit trigger is switched off for the rewrite (an audit row per fixed row would copy the old
-- id again) and the audit copies are rewritten in place instead, so audit.redact_subject, which
-- matches the id exactly, finds them.
--
-- credit_history has one row per customer id, so two rows that differ only in form collide. They are
-- merged into one row under the canonical id, keeping the most restrictive facts: the highest
-- defaults and arrears, the earliest customer_since, the earliest erasure_requested_at (a restricted
-- row stays restricted and its retention clock is not restarted; a restricted row has no
-- customer_since), the earliest created_at and the latest updated_at. credit_exemptions has no
-- uniqueness on the customer, so its rows are only renamed.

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

CREATE OR REPLACE FUNCTION canonicalise_customer_id() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $fn$
BEGIN
    NEW.customer_id := public.canonical_customer_id(NEW.customer_id);
    RETURN NEW;
END
$fn$;

ALTER TABLE credit_exemptions DISABLE TRIGGER audit_trigger_credit_exemptions;
ALTER TABLE credit_history DISABLE TRIGGER audit_trigger_credit_history;

UPDATE credit_exemptions SET customer_id = canonical_customer_id(customer_id)
WHERE customer_id <> canonical_customer_id(customer_id);

DROP TABLE IF EXISTS pg_temp.credit_history_merged;
CREATE TEMPORARY TABLE credit_history_merged AS
SELECT canonical_customer_id(customer_id) AS customer_id,
       CASE WHEN bool_or(erasure_requested_at IS NOT NULL) THEN NULL ELSE min(customer_since) END AS customer_since,
       max(defaults_last_24_months) AS defaults_last_24_months,
       max(arrears_amount) AS arrears_amount,
       min(created_at) AS created_at,
       max(updated_at) AS updated_at,
       min(erasure_requested_at) AS erasure_requested_at
FROM credit_history
WHERE canonical_customer_id(customer_id) IN (
    SELECT canonical_customer_id(customer_id) FROM credit_history
    WHERE customer_id <> canonical_customer_id(customer_id))
GROUP BY canonical_customer_id(customer_id);

DELETE FROM credit_history
WHERE canonical_customer_id(customer_id) IN (SELECT customer_id FROM credit_history_merged);

INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount, created_at, updated_at, erasure_requested_at)
SELECT customer_id, customer_since, defaults_last_24_months, arrears_amount, created_at, updated_at, erasure_requested_at
FROM credit_history_merged;

DROP TABLE credit_history_merged;

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name IN ('credit_history', 'credit_exemptions')
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name IN ('credit_history', 'credit_exemptions')
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> canonical_customer_id(new_data ->> 'customer_id');

ALTER TABLE credit_history ENABLE TRIGGER audit_trigger_credit_history;
ALTER TABLE credit_exemptions ENABLE TRIGGER audit_trigger_credit_exemptions;

-- The permanent safety net (see the header). Named so that it fires before any other BEFORE trigger.
DROP TRIGGER IF EXISTS a_canonical_customer_id ON credit_history;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON credit_history
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
DROP TRIGGER IF EXISTS a_canonical_customer_id ON credit_exemptions;
CREATE TRIGGER a_canonical_customer_id BEFORE INSERT OR UPDATE OF customer_id ON credit_exemptions
    FOR EACH ROW EXECUTE FUNCTION canonicalise_customer_id();
