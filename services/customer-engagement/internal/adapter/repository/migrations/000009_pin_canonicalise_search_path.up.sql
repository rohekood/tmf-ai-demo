-- Align the search_path pin of the canonicalise_customer_id() trigger function (000008) with agreement
-- 000009. 000008 pinned pg_catalog, pg_temp and called the hard-coded public.canonical_customer_id, which
-- stops working in a deployment whose application schema is not public.
--
-- The function now pins pg_catalog plus the schema canonical_customer_id lives in, read from the
-- catalog at migration time (no schema name is written into the file), and pg_temp last, so a temp
-- object cannot shadow either, and a same-named function in a schema a privileged session puts first on
-- its search_path is never called. The body calls it unqualified, resolved by the pinned path. No data
-- change; the trigger a_canonical_customer_id keeps pointing at the same function.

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
        RAISE EXCEPTION 'canonical_customer_id is not visible on the search_path; migration 000008 did not run here';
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
