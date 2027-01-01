-- Restores the trigger function of 000007: search_path pinned to pg_catalog, pg_temp and the function
-- called as public.canonical_customer_id. No data change.
SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION canonicalise_customer_id() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $fn$
BEGIN
    NEW.customer_id := public.canonical_customer_id(NEW.customer_id);
    RETURN NEW;
END
$fn$;
