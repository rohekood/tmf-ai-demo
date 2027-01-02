-- Tightens the schema lookup of 000009. That file read the schema of canonical_customer_id from the
-- catalog by name alone, so an overload with another signature in a second schema on the search_path
-- (a different function that happens to share the name) could be picked silently. The lookup now
-- resolves the (text) signature only, through to_regprocedure, which returns exactly one function: the
-- first one on the search_path, the one the trigger has always called. A missing function raises a clear
-- error. No data change; the trigger a_canonical_customer_id keeps pointing at the same function.
--
-- "More than one schema" cannot arise with the signature fixed: to_regprocedure returns the one function
-- the search_path resolves, and a same-signature twin in a later schema is shadowed by it.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

DO $pin$
DECLARE
    fn_oid regprocedure := to_regprocedure('canonical_customer_id(text)');
    fn_schema text;
BEGIN
    IF fn_oid IS NULL THEN
        RAISE EXCEPTION 'canonical_customer_id(text) is not visible on the search_path; migration 000008 did not run here';
    END IF;
    SELECT n.nspname INTO fn_schema
    FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
    WHERE p.oid = fn_oid::oid;
    EXECUTE format($def$
        CREATE OR REPLACE FUNCTION canonicalise_customer_id() RETURNS trigger
        LANGUAGE plpgsql
        SET search_path = pg_catalog, %I, pg_temp
        AS $fn$
        BEGIN
            NEW.customer_id := canonical_customer_id(NEW.customer_id);
            RETURN NEW;
        END
        $fn$
    $def$, fn_schema);
END
$pin$;
