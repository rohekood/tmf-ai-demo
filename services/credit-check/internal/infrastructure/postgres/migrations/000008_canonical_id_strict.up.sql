-- Tighten canonical_customer_id to the forms pkg/erasure.CanonicalCustomerID accepts (follow-up of
-- 000007; PERSONAL_DATA.md 4.13). The function took any ASCII byte before and after a dashed
-- uuid, because google/uuid's Parse ignores the first and last byte of a 38 byte value, so
-- "x<uuid>y", "[<uuid>]" or "{<uuid>]" was stored as the real customer's id. It now accepts only
-- hyphenated, 32 hex, {hyphenated} and urn:uuid:<hyphenated> (prefix in any case), like Go and the
-- Auth0 Action; anything else is only trimmed. Same name and signature, CREATE OR REPLACE, so the
-- existing BEFORE triggers pick it up. Shared inputs prove Go and SQL agree (canonical_sql_test.go).
--
-- No data rewrite, and the check below proves none is needed: every write of these columns has gone
-- through the trigger since migration 000007, which turned a junk-wrapped id into the bare
-- uuid, so no stored id is junk-wrapped (and what was stored is the uuid itself, so an erase by the
-- canonical id still finds it). The tombstone ledger holds only HMAC refs of canonical ids, computed
-- from the same bare uuid; they are unchanged. The check fails the migration if a row nevertheless holds
-- such a value (the trigger bypassed, e.g. session_replication_role = replica).

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

DO $check$
DECLARE
    n bigint;
BEGIN
    SELECT count(*) INTO n FROM credit_history
    WHERE customer_id ~ '^[\x01-\x7f][0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}[\x01-\x7f]$' AND customer_id !~ '^\{[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}$';
    IF n > 0 THEN
        RAISE EXCEPTION 'canonical_customer_id: % row(s) of credit_history.customer_id hold an id wrapped in two arbitrary bytes, which is no longer canonicalised; resolve them by hand', n;
    END IF;
    SELECT count(*) INTO n FROM credit_exemptions
    WHERE customer_id ~ '^[\x01-\x7f][0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}[\x01-\x7f]$' AND customer_id !~ '^\{[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\}$';
    IF n > 0 THEN
        RAISE EXCEPTION 'canonical_customer_id: % row(s) of credit_exemptions.customer_id hold an id wrapped in two arbitrary bytes, which is no longer canonicalised; resolve them by hand', n;
    END IF;
END
$check$;

-- The canonical form, IMMUTABLE, exactly what the Go side computes (erasure.CanonicalCustomerID of the
-- trimmed id): by byte length 36 (hyphenated), 38 ({hyphenated}), 45 (urn:uuid: in any case and
-- hyphenated) and 32 (hex only). The search_path is pinned: the body uses pg_catalog only.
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
