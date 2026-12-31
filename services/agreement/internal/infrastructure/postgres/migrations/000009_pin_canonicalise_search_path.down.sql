-- Restores the trigger function of 000006, without a pinned search_path. No data change.
SET LOCAL lock_timeout = '5s';

CREATE OR REPLACE FUNCTION canonicalise_customer_id() RETURNS trigger
LANGUAGE plpgsql
AS $fn$
BEGIN
    NEW.customer_id := canonical_customer_id(NEW.customer_id);
    RETURN NEW;
END
$fn$;
