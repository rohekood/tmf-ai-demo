-- Canonical customer ids (PERSONAL_DATA.md 4.13). The erase, the tombstone ledger and the
-- confirmation use the canonical form of a uuid customer id (lower case, hyphenated: erasure.CanonicalCustomerID),
-- and the service now canonicalises every id it writes and matches. These columns are varchar, so
-- rows written before may hold an id as it arrived (upper case, braced, urn:uuid:, unhyphenated),
-- which an erase by the canonical id would miss. This migration rewrites them, in the same form.
-- An id that is not a uuid is only trimmed. The statements are idempotent.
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
CREATE OR REPLACE FUNCTION pg_temp.canonical_customer_id(id text) RETURNS text
LANGUAGE sql IMMUTABLE AS $fn$
    SELECT CASE
        WHEN h ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN h
        WHEN h ~ '^[0-9a-f]{32}$' THEN substr(h, 1, 8) || '-' || substr(h, 9, 4) || '-' || substr(h, 13, 4) || '-' || substr(h, 17, 4) || '-' || substr(h, 21)
        ELSE btrim(id)
    END
    FROM (SELECT regexp_replace(lower(btrim(id)), '^(urn:uuid:|\{)|\}$', '', 'g') AS h) AS s
$fn$;

ALTER TABLE credit_exemptions DISABLE TRIGGER audit_trigger_credit_exemptions;
ALTER TABLE credit_history DISABLE TRIGGER audit_trigger_credit_history;

UPDATE credit_exemptions SET customer_id = pg_temp.canonical_customer_id(customer_id)
WHERE customer_id <> pg_temp.canonical_customer_id(customer_id);

DROP TABLE IF EXISTS pg_temp.credit_history_merged;
CREATE TEMPORARY TABLE credit_history_merged AS
SELECT pg_temp.canonical_customer_id(customer_id) AS customer_id,
       CASE WHEN bool_or(erasure_requested_at IS NOT NULL) THEN NULL ELSE min(customer_since) END AS customer_since,
       max(defaults_last_24_months) AS defaults_last_24_months,
       max(arrears_amount) AS arrears_amount,
       min(created_at) AS created_at,
       max(updated_at) AS updated_at,
       min(erasure_requested_at) AS erasure_requested_at
FROM credit_history
WHERE pg_temp.canonical_customer_id(customer_id) IN (
    SELECT pg_temp.canonical_customer_id(customer_id) FROM credit_history
    WHERE customer_id <> pg_temp.canonical_customer_id(customer_id))
GROUP BY pg_temp.canonical_customer_id(customer_id);

DELETE FROM credit_history
WHERE pg_temp.canonical_customer_id(customer_id) IN (SELECT customer_id FROM credit_history_merged);

INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount, created_at, updated_at, erasure_requested_at)
SELECT customer_id, customer_since, defaults_last_24_months, arrears_amount, created_at, updated_at, erasure_requested_at
FROM credit_history_merged;

DROP TABLE credit_history_merged;

UPDATE audit.logged_actions
SET original_data = jsonb_set(original_data, '{customer_id}', to_jsonb(pg_temp.canonical_customer_id(original_data ->> 'customer_id')))
WHERE table_name IN ('credit_history', 'credit_exemptions')
  AND original_data ->> 'customer_id' IS NOT NULL
  AND original_data ->> 'customer_id' <> pg_temp.canonical_customer_id(original_data ->> 'customer_id');

UPDATE audit.logged_actions
SET new_data = jsonb_set(new_data, '{customer_id}', to_jsonb(pg_temp.canonical_customer_id(new_data ->> 'customer_id')))
WHERE table_name IN ('credit_history', 'credit_exemptions')
  AND new_data ->> 'customer_id' IS NOT NULL
  AND new_data ->> 'customer_id' <> pg_temp.canonical_customer_id(new_data ->> 'customer_id');

ALTER TABLE credit_history ENABLE TRIGGER audit_trigger_credit_history;
ALTER TABLE credit_exemptions ENABLE TRIGGER audit_trigger_credit_exemptions;
DROP FUNCTION pg_temp.canonical_customer_id(text);
