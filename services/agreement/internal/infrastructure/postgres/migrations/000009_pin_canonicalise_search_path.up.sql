-- Pin the search_path of the canonicalise_customer_id() trigger function (follow-up of 000006).
-- It called canonical_customer_id unqualified with no pinned search_path, so in a session whose
-- search_path puts another writable schema first (a DBA or migration session), a same-named function
-- in that schema would run instead. It runs with invoker rights and is not SECURITY DEFINER, so the
-- app role gains nothing, but the exposure was real for the privileged sessions.
--
-- The function now pins pg_catalog plus the schema canonical_customer_id lives in, read from the
-- catalog at migration time (no schema name is written into the file, so a deployment that does not
-- use the public schema keeps working) and pg_temp last, so a temp object cannot shadow either. The body
-- is unchanged. No data change; the trigger a_canonical_customer_id keeps pointing at the same function.

-- Fail fast instead of stalling every replica's startup behind a long transaction (MIGRATIONS.md s.3).
SET LOCAL lock_timeout = '5s';

DO $pin$
DECLARE
    fn_schema text;
BEGIN
    SELECT n.nspname INTO fn_schema
    FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
    WHERE p.proname = 'canonical_customer_id' AND pg_function_is_visible(p.oid);
    IF fn_schema IS NULL THEN
        RAISE EXCEPTION 'canonical_customer_id is not visible on the search_path; migration 000006 did not run here';
    END IF;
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
