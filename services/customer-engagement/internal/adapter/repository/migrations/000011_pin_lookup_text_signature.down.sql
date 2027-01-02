-- Restores the name-only catalog lookup of 000009. No data change.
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
